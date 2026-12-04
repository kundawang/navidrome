package server

import (
	"context"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/core/ldapauth"
	"github.com/navidrome/navidrome/db"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/persistence"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("LDAP-backed login", func() {
	var (
		ctx context.Context
		ds  model.DataStore
	)

	BeforeEach(func() {
		ctx = GinkgoT().Context()
		ds = persistence.New(db.Db())
		conf.Update(func(c *conf.Options) { c.LDAP.Enabled = true })
	})

	AfterEach(func() {
		directoryAuthenticator = nil
	})

	stubDirectory := func(result *ldapauth.LoginResult, err error) {
		directoryAuthenticator = func(_ context.Context, _ model.DataStore, _, _ string) (*ldapauth.LoginResult, error) {
			return result, err
		}
	}

	createLocal := func(name, password string, admin bool) *model.User {
		u := model.User{UserName: name, Name: name, NewPassword: password, IsAdmin: admin}
		Expect(ds.User().Put(ctx, &u)).To(Succeed())
		stored, err := ds.User().FindByUsername(ctx, name)
		Expect(err).ToNot(HaveOccurred())
		return stored
	}

	It("returns the directory user on a successful bind", func() {
		u := createLocal("alice", "local-secret", false)
		stubDirectory(&ldapauth.LoginResult{User: u, Managed: true}, nil)

		got, err := validateLogin(ctx, ds, "alice", "directory-secret")
		Expect(err).ToNot(HaveOccurred())
		Expect(got.ID).To(Equal(u.ID))
	})

	It("rejects a definitive directory failure even when the local password would work", func() {
		createLocal("bob", "local-secret", false)
		stubDirectory(nil, ldapauth.ErrInvalidCredentials)

		got, err := validateLogin(ctx, ds, "bob", "local-secret")
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(BeNil())
	})

	It("allows the local admin break-glass account during a directory outage", func() {
		admin := createLocal("root-admin", "admin-secret", true)
		stubDirectory(nil, ldapauth.ErrDirectoryFailure)

		got, err := validateLogin(ctx, ds, "root-admin", "admin-secret")
		Expect(err).ToNot(HaveOccurred())
		Expect(got.ID).To(Equal(admin.ID))
	})

	It("denies the break-glass fallback to a non-admin during a directory outage", func() {
		createLocal("regular", "local-secret", false)
		stubDirectory(nil, ldapauth.ErrDirectoryFailure)

		got, err := validateLogin(ctx, ds, "regular", "local-secret")
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(BeNil())
	})

	It("keeps local-only behavior when LDAP is disabled", func() {
		conf.Update(func(c *conf.Options) { c.LDAP.Enabled = false })
		u := createLocal("carol", "local-secret", false)
		stubDirectory(nil, ldapauth.ErrInvalidCredentials)

		got, err := validateLogin(ctx, ds, "carol", "local-secret")
		Expect(err).ToNot(HaveOccurred())
		Expect(got.ID).To(Equal(u.ID))
	})
})
