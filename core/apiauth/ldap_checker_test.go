package apiauth

import (
	"context"
	"errors"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/core/ldapauth"
	"github.com/navidrome/navidrome/model"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeDirectory is a test double for the ldapauth.Authenticator's Login entry point.
type fakeDirectory struct {
	result   *ldapauth.LoginResult
	err      error
	calls    int
	lastUser string
	lastPass string
}

func (f *fakeDirectory) Login(_ context.Context, _ model.DataStore, login, password string) (*ldapauth.LoginResult, error) {
	f.calls++
	f.lastUser, f.lastPass = login, password
	return f.result, f.err
}

var _ = Describe("LDAP credential checker", func() {
	var (
		ctx       context.Context
		directory *fakeDirectory
		svc       *Service
	)

	BeforeEach(func() {
		ctx = GinkgoT().Context()
		directory = &fakeDirectory{}
	})

	enableLDAP := func() {
		conf.Update(func(c *conf.Options) { c.LDAP.Enabled = true })
		svc = NewWithDirectory(realDS, directory)
	}

	It("is skipped entirely when LDAP is disabled", func() {
		conf.Update(func(c *conf.Options) { c.LDAP.Enabled = false })
		svc = NewWithDirectory(realDS, directory)
		u := createUser(ctx, "local-pw", false)

		issued, err := svc.Login(ctx, u.UserName, "local-pw", meta, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(issued.User.ID).To(Equal(u.ID))
		Expect(directory.calls).To(BeZero())
	})

	It("authenticates a directory user and provisions the local account", func() {
		enableLDAP()
		u := createUser(ctx, "unused-local-pw", false)
		directory.result = &ldapauth.LoginResult{User: &u, Managed: true}

		issued, err := svc.Login(ctx, u.UserName, "directory-pw", meta, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(issued.User.ID).To(Equal(u.ID))
		Expect(directory.lastPass).To(Equal("directory-pw"))
	})

	It("fails closed on a definitive directory rejection despite a valid local password", func() {
		enableLDAP()
		u := createUser(ctx, "local-pw", false)
		directory.err = ldapauth.ErrInvalidCredentials

		_, err := svc.Login(ctx, u.UserName, "local-pw", meta, nil)
		Expect(err).To(MatchError(model.ErrInvalidAuth))
	})

	It("lets the break-glass local admin in on a directory outage", func() {
		enableLDAP()
		admin := createUser(ctx, "break-glass", true)
		directory.err = ldapauth.ErrDirectoryFailure

		issued, err := svc.Login(ctx, admin.UserName, "break-glass", meta, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(issued.User.ID).To(Equal(admin.ID))
	})

	It("does not let an ordinary local user fall back during a directory outage", func() {
		enableLDAP()
		regular := createUser(ctx, "local-pw", false)
		directory.err = ldapauth.ErrDirectoryFailure

		_, err := svc.Login(ctx, regular.UserName, "local-pw", meta, nil)
		Expect(err).To(MatchError(model.ErrInvalidAuth))
	})

	It("maps every non-infrastructure directory error to the same rejection", func() {
		enableLDAP()
		directory.err = errors.New("ambiguous")

		_, err := svc.Login(ctx, "alice", "pw", meta, nil)
		Expect(err).To(MatchError(model.ErrInvalidAuth))
	})
})
