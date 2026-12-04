package ldapauth

import (
	"context"
	"errors"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/consts"
	"github.com/navidrome/navidrome/db"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/persistence"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("LDAP login and local account mapping", func() {
	var (
		ctx     context.Context
		ds      model.DataStore
		server  *fakeLDAP
		options conf.LDAPOptions
		auth    *Authenticator
	)

	BeforeEach(func() {
		ctx = GinkgoT().Context()
		ds = persistence.New(db.Db())
	})

	start := func(entries []fakeEntry) {
		server = startFakeLDAP(ctx, entries)
		options = testConfig(server.url())
		auth = New(options)
		DeferCleanup(server.close)
	}

	countUsers := func() int64 {
		n, err := ds.User().CountAll(ctx)
		Expect(err).ToNot(HaveOccurred())
		return n
	}

	It("provisions a local user on first login and reuses it afterwards", func() {
		start([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic)})

		res, err := auth.Login(ctx, ds, "alice", userPW)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Managed).To(BeTrue())
		Expect(res.User.UserName).To(Equal("alice"))
		Expect(countUsers()).To(Equal(int64(1)))

		again, err := auth.Login(ctx, ds, "alice", userPW)
		Expect(err).ToNot(HaveOccurred())
		Expect(again.User.ID).To(Equal(res.User.ID))
		Expect(countUsers()).To(Equal(int64(1)))
	})

	It("follows a directory rename through the stable identity instead of creating a second user", func() {
		start([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic)})
		first, err := auth.Login(ctx, ds, "alice", userPW)
		Expect(err).ToNot(HaveOccurred())

		renamed := directoryUser("alice.new", "uuid-1", groupMusic)
		renamed.attributes["displayName"] = []string{"Alice Renamed"}
		server.setEntries([]fakeEntry{renamed})

		second, err := auth.Login(ctx, ds, "alice.new", userPW)
		Expect(err).ToNot(HaveOccurred())
		Expect(second.User.ID).To(Equal(first.User.ID))
		Expect(second.User.UserName).To(Equal("alice.new"))
		Expect(second.User.Name).To(Equal("Alice Renamed"))
		Expect(countUsers()).To(Equal(int64(1)))

		// The old name is gone from the directory, so it must not provision another account.
		_, err = auth.Login(ctx, ds, "alice", userPW)
		Expect(err).To(MatchError(ErrNotFound))
		Expect(countUsers()).To(Equal(int64(1)))
	})

	It("maps a directory identity onto an existing same-name local account", func() {
		local := model.User{
			UserName: "alice", Name: "Local Alice",
			NewPassword: "local-password", IsAdmin: true,
		}
		Expect(ds.User().Put(ctx, &local)).To(Succeed())
		stored, err := ds.User().FindByUsername(ctx, "alice")
		Expect(err).ToNot(HaveOccurred())

		start([]fakeEntry{directoryUser("alice", "uuid-7", groupMusic)})
		res, err := auth.Login(ctx, ds, "alice", userPW)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.User.ID).To(Equal(stored.ID))
		Expect(res.User.IsAdmin).To(BeTrue(), "directory sync must not take local admin rights")
	})

	It("reuses the same local account when a directory object is recreated with a new identity", func() {
		start([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic)})
		first, err := auth.Login(ctx, ds, "alice", userPW)
		Expect(err).ToNot(HaveOccurred())

		start([]fakeEntry{directoryUser("alice", "uuid-recreated", groupMusic)})
		second, err := auth.Login(ctx, ds, "alice", userPW)
		Expect(err).ToNot(HaveOccurred())
		Expect(second.User.ID).To(Equal(first.User.ID))
		Expect(countUsers()).To(Equal(int64(1)))
	})

	It("refuses a session when the group is revoked and creates no account", func() {
		start([]fakeEntry{directoryUser("carol", "uuid-3", groupOther)})
		_, err := auth.Login(ctx, ds, "carol", userPW)
		Expect(err).To(MatchError(ErrInvalidCredentials))
		Expect(countUsers()).To(BeZero())
	})

	It("refuses a session for a deactivated account", func() {
		disabled := directoryUser("erin", "uuid-5", groupMusic)
		disabled.disabled = true
		start([]fakeEntry{disabled})
		_, err := auth.Login(ctx, ds, "erin", userPW)
		Expect(err).To(MatchError(ErrInvalidCredentials))
		Expect(countUsers()).To(BeZero())
	})

	It("returns a directory failure on timeout so the caller can apply its fallback policy", func() {
		start([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic)})
		server.hang = true
		options.Timeout = 100 * time.Millisecond
		_, err := New(options).Login(ctx, ds, "alice", userPW)
		Expect(err).To(MatchError(ErrDirectoryFailure))
		Expect(countUsers()).To(BeZero())
	})

	It("provisions the first directory user as admin only when the database has no users", func() {
		start([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic)})
		first, err := auth.Login(ctx, ds, "alice", userPW)
		Expect(err).ToNot(HaveOccurred())
		Expect(first.User.IsAdmin).To(BeTrue())

		second, err := auth.Login(ctx, ds, "alice", userPW)
		Expect(err).ToNot(HaveOccurred())
		Expect(second.User.IsAdmin).To(BeTrue())

		// A later, different directory user is a regular user.
		server.setEntries([]fakeEntry{
			directoryUser("alice", "uuid-1", groupMusic),
			directoryUser("bob", "uuid-2", groupMusic),
		})
		bob, err := auth.Login(ctx, ds, "bob", userPW)
		Expect(err).ToNot(HaveOccurred())
		Expect(bob.User.IsAdmin).To(BeFalse())
	})

	It("never stores the directory password on the local account", func() {
		start([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic)})
		_, err := auth.Login(ctx, ds, "alice", userPW)
		Expect(err).ToNot(HaveOccurred())
		stored, err := ds.User().FindByUsernameWithPassword(ctx, "alice")
		Expect(err).ToNot(HaveOccurred())
		Expect(stored.Password).To(HavePrefix(consts.PasswordAutogenPrefix))
		Expect(stored.Password).ToNot(ContainSubstring(userPW))
	})

	It("surfaces unexpected datastore errors instead of hiding them as credential failures", func() {
		start([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic)})
		_, err := auth.Login(ctx, &failingDataStore{DataStore: ds}, "alice", userPW)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, ErrInvalidCredentials)).To(BeFalse())
	})
})
