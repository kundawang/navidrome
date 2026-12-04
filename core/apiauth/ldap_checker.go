package apiauth

import (
	"context"
	"errors"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/core/ldapauth"
	"github.com/navidrome/navidrome/model"
)

// DirectoryAuthenticator is the slice of ldapauth.Authenticator used here, so tests can
// substitute a fake without importing concrete LDAP plumbing.
type DirectoryAuthenticator interface {
	Login(ctx context.Context, ds model.DataStore, login, password string) (*ldapauth.LoginResult, error)
}

type ldapChecker struct {
	ds    model.DataStore
	dauth DirectoryAuthenticator
}

// Check owns every login while LDAP is enabled: a directory "no" ends the chain, so a disabled or
// de-grouped directory user can never succeed against a stale local password. On an infrastructure
// failure it yields only for an existing local admin, the documented break-glass account; ordinary
// users stay locked out until the directory recovers.
func (c ldapChecker) Check(ctx context.Context, username, password string) (CredentialResult, error) {
	if !conf.Server().LDAP.Enabled {
		return CredentialResult{Outcome: NotMine}, nil
	}
	res, err := c.dauth.Login(ctx, c.ds, username, password)
	if err == nil {
		return CredentialResult{Outcome: Authenticated, User: res.User, Provider: "ldap"}, nil
	}
	if errors.Is(err, ldapauth.ErrDirectoryFailure) && c.isLocalAdmin(ctx, username) {
		return CredentialResult{Outcome: NotMine}, nil
	}
	// Wrong password, unknown/ambiguous entry, revoked group, or an outage for a non-admin:
	// fail closed, the chain must stop here.
	return CredentialResult{Outcome: Rejected}, nil
}

func (c ldapChecker) isLocalAdmin(ctx context.Context, username string) bool {
	u, err := c.ds.User().FindByUsernameWithPassword(ctx, username)
	if err != nil || u == nil {
		return false
	}
	return u.IsAdmin
}
