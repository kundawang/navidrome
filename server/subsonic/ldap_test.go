package subsonic

import (
	"context"
	"net/http"
	"net/http/httptest"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/consts"
	"github.com/navidrome/navidrome/core/ldapauth"
	"github.com/navidrome/navidrome/db"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/request"
	"github.com/navidrome/navidrome/persistence"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Subsonic LDAP authentication", func() {
	var (
		ctx context.Context
		ds  model.DataStore
		w   *httptest.ResponseRecorder
	)

	BeforeEach(func() {
		ctx = GinkgoT().Context()
		ds = persistence.New(db.Db())
		w = httptest.NewRecorder()
		conf.Update(func(c *conf.Options) { c.LDAP.Enabled = true })
	})

	AfterEach(func() {
		directoryAuthenticator = nil
	})

	stub := func(result *ldapauth.LoginResult, err error) {
		directoryAuthenticator = func(_ context.Context, _ model.DataStore, _, _ string) (*ldapauth.LoginResult, error) {
			return result, err
		}
	}

	It("accepts a plain password verified by the directory", func() {
		u := model.User{UserName: "alice", Name: "Alice", NewPassword: "irrelevant-local"}
		Expect(ds.User().Put(ctx, &u)).To(Succeed())
		stub(&ldapauth.LoginResult{User: &u, Managed: true}, nil)

		r := newGetRequest("u=alice", "p=directory-pw", "v=1.16.1", "c=test-client")
		next := &mockHandler{}
		authenticate(ds)(next).ServeHTTP(w, r)

		Expect(w.Code).To(Equal(http.StatusOK))
		Expect(next.called).To(BeTrue())
		user, _ := request.UserFrom(next.req.Context())
		Expect(user.UserName).To(Equal("alice"))
	})

	It("provisions and accepts a directory user that has no local row yet", func() {
		u := model.User{UserName: "newcomer", Name: "New Comer", NewPassword: consts.PasswordAutogenPrefix + "x"}
		stub(&ldapauth.LoginResult{User: &u, Managed: true}, nil)

		r := newGetRequest("u=newcomer", "p=directory-pw", "v=1.16.1", "c=test-client")
		next := &mockHandler{}
		authenticate(ds)(next).ServeHTTP(w, r)

		Expect(next.called).To(BeTrue())
	})

	It("rejects when the directory rejects the password, never weakening to the local one", func() {
		u := model.User{UserName: "bob", Name: "Bob", NewPassword: "local-pw"}
		Expect(ds.User().Put(ctx, &u)).To(Succeed())
		stub(nil, ldapauth.ErrInvalidCredentials)

		r := newGetRequest("u=bob", "p=local-pw", "v=1.16.1", "c=test-client")
		next := &mockHandler{}
		authenticate(ds)(next).ServeHTTP(w, r)

		Expect(w.Body.String()).To(ContainSubstring(`code="40"`))
		Expect(next.called).To(BeFalse())
	})

	It("does not consult the directory for token/salt authentication", func() {
		u := model.User{UserName: "carol", Name: "Carol", NewPassword: "local-pw"}
		Expect(ds.User().Put(ctx, &u)).To(Succeed())
		called := false
		stub(nil, ldapauth.ErrInvalidCredentials)
		directoryAuthenticator = func(context.Context, model.DataStore, string, string) (*ldapauth.LoginResult, error) {
			called = true
			return nil, ldapauth.ErrInvalidCredentials
		}

		r := newGetRequest("u=carol", "t=deadbeef", "s=salt", "v=1.16.1", "c=test-client")
		next := &mockHandler{}
		authenticate(ds)(next).ServeHTTP(w, r)

		Expect(called).To(BeFalse())
	})

	It("fails closed on a directory outage for a non-admin, never accepting an unverified password", func() {
		u := model.User{UserName: "dave", Name: "Dave", NewPassword: "local-pw"}
		Expect(ds.User().Put(ctx, &u)).To(Succeed())
		stub(nil, ldapauth.ErrDirectoryFailure)

		r := newGetRequest("u=dave", "p=local-pw", "v=1.16.1", "c=test-client")
		next := &mockHandler{}
		authenticate(ds)(next).ServeHTTP(w, r)

		Expect(w.Body.String()).To(ContainSubstring(`code="40"`))
		Expect(next.called).To(BeFalse())
	})

	It("admits the local admin break-glass account during a directory outage", func() {
		admin := model.User{UserName: "root-admin", Name: "Root", NewPassword: "admin-pw", IsAdmin: true}
		Expect(ds.User().Put(ctx, &admin)).To(Succeed())
		stub(nil, ldapauth.ErrDirectoryFailure)

		r := newGetRequest("u=root-admin", "p=admin-pw", "v=1.16.1", "c=test-client")
		next := &mockHandler{}
		authenticate(ds)(next).ServeHTTP(w, r)

		Expect(next.called).To(BeTrue())
		user, _ := request.UserFrom(next.req.Context())
		Expect(user.UserName).To(Equal("root-admin"))
	})

	It("does not grant break-glass to an admin with the wrong local password", func() {
		admin := model.User{UserName: "root-admin", Name: "Root", NewPassword: "admin-pw", IsAdmin: true}
		Expect(ds.User().Put(ctx, &admin)).To(Succeed())
		stub(nil, ldapauth.ErrDirectoryFailure)

		r := newGetRequest("u=root-admin", "p=wrong", "v=1.16.1", "c=test-client")
		next := &mockHandler{}
		authenticate(ds)(next).ServeHTTP(w, r)

		Expect(w.Body.String()).To(ContainSubstring(`code="40"`))
		Expect(next.called).To(BeFalse())
	})
})
