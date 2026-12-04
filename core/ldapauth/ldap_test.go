package ldapauth

import (
	"context"
	"net"
	"time"

	"github.com/navidrome/navidrome/conf"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	serviceDN  = "cn=navidrome,dc=example,dc=org"
	servicePW  = "svc-password"
	baseDN     = "dc=example,dc=org"
	userPW     = "password"
	groupMusic = "cn=navidrome-users,ou=groups,dc=example,dc=org"
	groupOther = "cn=other-team,ou=groups,dc=example,dc=org"
)

func testConfig(serverURL string) conf.LDAPOptions {
	return conf.LDAPOptions{
		Enabled:           true,
		URL:               serverURL,
		BindDN:            serviceDN,
		BindPassword:      servicePW,
		BaseDN:            baseDN,
		SearchFilter:      "(uid=%s)",
		AllowedGroups:     []string{groupMusic},
		IdentityAttribute: "entryUUID",
		UsernameAttribute: "uid",
		NameAttribute:     "displayName",
		EmailAttribute:    "mail",
		MemberAttribute:   "memberOf",
		Timeout:           2 * time.Second,
	}
}

func directoryUser(uid, uuid string, groups ...string) fakeEntry {
	attrs := map[string][]string{
		"uid":         {uid},
		"entryUUID":   {uuid},
		"displayName": {uid + " Display"},
		"mail":        {uid + "@example.com"},
		"memberOf":    groups,
	}
	return fakeEntry{
		dn:         "uid=" + uid + ",ou=users," + baseDN,
		attributes: attrs,
	}
}

var _ = Describe("Authenticator against the fake directory", func() {
	var (
		ctx     context.Context
		server  *fakeLDAP
		auth    *Authenticator
		options conf.LDAPOptions
	)

	BeforeEach(func() {
		ctx = GinkgoT().Context()
	})

	startServer := func(entries []fakeEntry) {
		server = startFakeLDAP(ctx, entries)
		options = testConfig(server.url())
		auth = New(options)
		DeferCleanup(server.close)
	}

	Describe("a user in an allowed group", func() {
		BeforeEach(func() {
			startServer([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic)})
		})

		It("binds and returns the directory identity", func() {
			entry, err := auth.Authenticate(ctx, "alice", userPW)
			Expect(err).ToNot(HaveOccurred())
			Expect(entry.Identity).To(Equal("uuid-1"))
			Expect(entry.Username).To(Equal("alice"))
			Expect(entry.Name).To(Equal("alice Display"))
			Expect(entry.Email).To(Equal("alice@example.com"))
			Expect(entry.Allowed).To(BeTrue())
		})

		It("normalizes the submitted login name before searching", func() {
			entry, err := auth.Authenticate(ctx, "  alice  ", userPW)
			Expect(err).ToNot(HaveOccurred())
			Expect(entry.Username).To(Equal("alice"))
		})

		It("rejects a wrong password without a local fallback", func() {
			_, err := auth.Authenticate(ctx, "alice", "nope")
			Expect(err).To(MatchError(ErrInvalidCredentials))
		})
	})

	Describe("group membership", func() {
		It("admits a user in one of two groups", func() {
			startServer([]fakeEntry{directoryUser("bob", "uuid-2", groupOther, groupMusic)})
			entry, err := auth.Authenticate(ctx, "bob", userPW)
			Expect(err).ToNot(HaveOccurred())
			Expect(entry.Allowed).To(BeTrue())
		})

		It("rejects a user whose only group was revoked", func() {
			startServer([]fakeEntry{directoryUser("carol", "uuid-3", groupOther)})
			_, err := auth.Authenticate(ctx, "carol", userPW)
			Expect(err).To(MatchError(ErrInvalidCredentials))
		})

		It("treats an empty allow-list as no group restriction", func() {
			startServer([]fakeEntry{directoryUser("dave", "uuid-4", groupOther)})
			options.AllowedGroups = nil
			entry, err := New(options).Authenticate(ctx, "dave", userPW)
			Expect(err).ToNot(HaveOccurred())
			Expect(entry.Allowed).To(BeTrue())
		})
	})

	Describe("directory rejections", func() {
		It("returns ErrNotFound for an unknown login", func() {
			startServer([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic)})
			_, err := auth.Authenticate(ctx, "ghost", userPW)
			Expect(err).To(MatchError(ErrNotFound))
		})

		It("rejects a duplicate entry instead of picking one", func() {
			twin := directoryUser("alice", "uuid-twin", groupMusic)
			twin.dn = "uid=alice,ou=contractors," + baseDN
			startServer([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic), twin})
			_, err := auth.Authenticate(ctx, "alice", userPW)
			Expect(err).To(MatchError(ErrAmbiguousEntry))
		})

		It("rejects a deactivated account whose password is still presented", func() {
			disabled := directoryUser("erin", "uuid-5", groupMusic)
			disabled.disabled = true
			startServer([]fakeEntry{disabled})
			_, err := auth.Authenticate(ctx, "erin", userPW)
			Expect(err).To(MatchError(ErrInvalidCredentials))
		})

		It("rejects empty credentials before touching the directory", func() {
			startServer([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic)})
			_, err := auth.Authenticate(ctx, "alice", "")
			Expect(err).To(MatchError(ErrInvalidCredentials))
		})
	})

	Describe("directory failures", func() {
		It("maps an unreachable directory to a directory failure", func() {
			lc := net.ListenConfig{}
			listener, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
			Expect(err).ToNot(HaveOccurred())
			deadURL := "ldap://" + listener.Addr().String()
			Expect(listener.Close()).To(Succeed())

			cfg := testConfig(deadURL)
			_, err = New(cfg).Authenticate(ctx, "alice", userPW)
			Expect(err).To(MatchError(ErrDirectoryFailure))
		})

		It("reports a service-account bind failure as a directory failure", func() {
			startServer([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic)})
			options.BindPassword = "wrong-service-password"
			_, err := New(options).Authenticate(ctx, "alice", userPW)
			Expect(err).To(MatchError(ErrDirectoryFailure))
		})

		It("maps a directory timeout to a directory failure", func() {
			startServer([]fakeEntry{directoryUser("alice", "uuid-1", groupMusic)})
			server.hang = true
			options.Timeout = 100 * time.Millisecond
			start := time.Now()
			_, err := New(options).Authenticate(ctx, "alice", userPW)
			Expect(err).To(MatchError(ErrDirectoryFailure))
			Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second))
		})

		It("fails when the entry lacks the stable identity attribute", func() {
			entry := directoryUser("frank", "uuid-6", groupMusic)
			delete(entry.attributes, "entryUUID")
			startServer([]fakeEntry{entry})
			_, err := auth.Authenticate(ctx, "frank", userPW)
			Expect(err).To(MatchError(ErrDirectoryFailure))
		})
	})
})
