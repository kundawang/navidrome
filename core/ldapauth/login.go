package ldapauth

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/navidrome/navidrome/consts"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/id"
)

// propertyPrefix namespaces the stable directory ID mapped to one local user, so a rename in the
// directory updates the existing account instead of provisioning a second one.
const propertyPrefix = "LDAPIdentity:"

type identityStore struct {
	ds model.DataStore
}

func (s identityStore) key(identity string) string {
	return propertyPrefix + identity
}

// userIDFor returns the local user previously mapped to identity, or "" when there is none yet.
func (s identityStore) userIDFor(ctx context.Context, identity string) (string, error) {
	userID, err := s.ds.Property().DefaultGet(ctx, s.key(identity), "")
	if err != nil {
		return "", fmt.Errorf("looking up LDAP identity: %w", err)
	}
	return userID, nil
}

func (s identityStore) mapIdentity(ctx context.Context, identity, userID string) error {
	if err := s.ds.Property().Put(ctx, s.key(identity), userID); err != nil {
		return fmt.Errorf("storing LDAP identity: %w", err)
	}
	return nil
}

// LoginResult tells the caller which local user authenticated and whether the directory is the
// authority behind it. Only DirectoryFailure leaves the caller free to try another mechanism.
type LoginResult struct {
	User    *model.User
	Managed bool
}

// Login runs the full LDAP flow and reconciles the local account in one place for every API.
// Returned errors:
//   - ErrInvalidCredentials: bind failed, no entry, duplicate entry, or group revoked.
//     Callers must reject the session without falling back to a weaker local password.
//   - ErrDirectoryFailure: timeout or any other directory/infra error. Callers may fall back to
//     local credentials for the break-glass admin only.
func (a *Authenticator) Login(ctx context.Context, ds model.DataStore, login, password string) (*LoginResult, error) {
	entry, err := a.Authenticate(ctx, login, password)
	if err != nil {
		return nil, err
	}

	store := identityStore{ds: ds}
	user, err := store.resolveUser(ctx, ds, entry)
	if err != nil {
		return nil, err
	}
	if err = ds.User().UpdateLastLoginAt(ctx, user.ID); err != nil {
		log.Warn(ctx, "LDAP: could not update last login", "user", user.UserName, err)
	}
	return &LoginResult{User: user, Managed: true}, nil
}

// resolveUser maps the stable directory identity to a local user, creating the account on first
// login or adopting an existing same-name account. A rename only updates UserName on the mapped row.
func (s identityStore) resolveUser(ctx context.Context, ds model.DataStore, entry *DirectoryEntry) (*model.User, error) {
	userRepo := ds.User()

	if userID, err := s.userIDFor(ctx, entry.Identity); err != nil {
		return nil, err
	} else if userID != "" {
		u, err := userRepo.Get(ctx, userID)
		if err == nil {
			return s.syncProfile(ctx, userRepo, u, entry)
		}
		if !errors.Is(err, model.ErrNotFound) {
			return nil, err
		}
		log.Warn(ctx, "LDAP: mapped local user no longer exists, remapping identity", "identity", entry.Identity)
	}

	// No identity mapping yet: adopt a same-name local account when exactly one exists, else create.
	u, err := userRepo.FindByUsername(ctx, entry.Username)
	switch {
	case err == nil:
		if err = s.mapIdentity(ctx, entry.Identity, u.ID); err != nil {
			return nil, err
		}
		return s.syncProfile(ctx, userRepo, u, entry)
	case !errors.Is(err, model.ErrNotFound):
		return nil, err
	}

	count, err := userRepo.CountAll(ctx)
	if err != nil {
		return nil, err
	}
	newUser := model.User{
		ID:          id.NewRandom(),
		UserName:    entry.Username,
		Name:        entry.Name,
		Email:       entry.Email,
		NewPassword: consts.PasswordAutogenPrefix + id.NewRandom(),
		// The very first directory user becomes admin only while the database has no users at all.
		IsAdmin: count == 0,
	}
	if err = userRepo.Put(ctx, &newUser); err != nil {
		return nil, fmt.Errorf("creating LDAP user: %w", err)
	}
	if err = s.mapIdentity(ctx, entry.Identity, newUser.ID); err != nil {
		return nil, err
	}
	created, err := userRepo.Get(ctx, newUser.ID)
	if err != nil {
		return nil, err
	}
	log.Info(ctx, "LDAP: provisioned new user", "user", created.UserName, "identity", entry.Identity)
	return created, nil
}

// syncProfile mirrors directory-controlled fields onto the mapped user without touching local
// state such as admin flag, libraries or playlists.
func (s identityStore) syncProfile(ctx context.Context, userRepo model.UserRepository, u *model.User, entry *DirectoryEntry) (*model.User, error) {
	changed := false
	if !strings.EqualFold(u.UserName, entry.Username) {
		log.Info(ctx, "LDAP: directory user renamed, updating local account", "old", u.UserName, "new", entry.Username, "identity", entry.Identity)
		u.UserName = entry.Username
		changed = true
	}
	if u.Name != entry.Name {
		u.Name = entry.Name
		changed = true
	}
	if u.Email != entry.Email {
		u.Email = entry.Email
		changed = true
	}
	if changed {
		if err := userRepo.Put(ctx, u); err != nil {
			return nil, fmt.Errorf("updating LDAP user profile: %w", err)
		}
		updated, err := userRepo.Get(ctx, u.ID)
		if err != nil {
			return nil, err
		}
		u = updated
	}
	return u, nil
}
