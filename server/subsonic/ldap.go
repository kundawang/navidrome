package subsonic

import (
	"context"
	"errors"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/core/ldapauth"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
)

// directoryAuthenticator is overridable in subsonic tests.
var directoryAuthenticator func(ctx context.Context, ds model.DataStore, username, password string) (*ldapauth.LoginResult, error)

func ldapEnabled() bool {
	return conf.Server().LDAP.Enabled
}

// authenticateLDAPPassword returns the local user on a successful directory bind. A definitive
// directory rejection maps to ErrInvalidAuth so the request fails without a local fallback; an
// outage maps to ErrNotAvailable so only the caller's break-glass local-admin path may continue.
func authenticateLDAPPassword(ctx context.Context, ds model.DataStore, username, password string) (*model.User, error) {
	login := func() (*ldapauth.LoginResult, error) {
		if directoryAuthenticator != nil {
			return directoryAuthenticator(ctx, ds, username, password)
		}
		return ldapauth.New(conf.Server().LDAP).Login(ctx, ds, username, password)
	}
	result, err := login()
	if err == nil {
		return result.User, nil
	}
	if errors.Is(err, ldapauth.ErrDirectoryFailure) {
		log.Warn(ctx, "API: LDAP unavailable during Subsonic login", "user", username, err)
		return nil, model.ErrNotAvailable
	}
	log.Warn(ctx, "API: LDAP rejected Subsonic login", "user", username, err)
	return nil, model.ErrInvalidAuth
}

// localAdminBreakGlass validates a local password and admits only an existing admin, matching the
// native login's outage policy.
func localAdminBreakGlass(ctx context.Context, ds model.DataStore, username, pass string) (*model.User, error) {
	usr, err := ds.User().FindByUsernameWithPassword(ctx, username)
	if err != nil {
		return nil, model.ErrInvalidAuth
	}
	if usr.Password != pass || !usr.IsAdmin {
		return nil, model.ErrInvalidAuth
	}
	return usr, nil
}
