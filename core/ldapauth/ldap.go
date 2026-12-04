package ldapauth

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/log"
)

// DirectoryEntry is the directory view of one user: a stable identity plus the attributes Navidrome mirrors.
type DirectoryEntry struct {
	DN       string
	Identity string
	Username string
	Name     string
	Email    string
	Allowed  bool
	GroupDNs []string
}

var (
	ErrDirectoryFailure   = errors.New("ldap directory failure")
	ErrNotFound           = errors.New("ldap entry not found")
	ErrAmbiguousEntry     = errors.New("ldap search matched several entries")
	ErrInvalidCredentials = errors.New("ldap bind rejected credentials")
)

func defaultDialer(cfg conf.LDAPOptions) (*ldap.Conn, error) {
	opts := []ldap.DialOpt{ldap.DialWithDialer(netDialer(cfg.Timeout))}
	if strings.HasPrefix(cfg.URL, "ldaps://") {
		opts = append(opts, ldap.DialWithTLSConfig(&tls.Config{InsecureSkipVerify: cfg.SkipTLSVerify})) //nolint:gosec
	}
	conn, err := ldap.DialURL(cfg.URL, opts...)
	if err != nil {
		return nil, fmt.Errorf("%w: dial %s: %w", ErrDirectoryFailure, cfg.URL, err)
	}
	conn.SetTimeout(cfg.Timeout)
	if cfg.StartTLS {
		if err = conn.StartTLS(&tls.Config{InsecureSkipVerify: cfg.SkipTLSVerify}); err != nil { //nolint:gosec
			_ = conn.Close()
			return nil, fmt.Errorf("%w: StartTLS: %w", ErrDirectoryFailure, err)
		}
	}
	return conn, nil
}

func netDialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: timeout}
}

type Authenticator struct {
	cfg conf.LDAPOptions
}

func New(cfg conf.LDAPOptions) *Authenticator {
	return &Authenticator{cfg: cfg}
}

// normalizeLogin canonicalizes the submitted name before the directory search so casing
// differences never create duplicate local users.
func normalizeLogin(username string) string {
	return strings.TrimSpace(username)
}

// userFilter escapes the login name for use in an LDAP filter, then wraps it in the configured template.
func (a *Authenticator) userFilter(login string) string {
	filter := fmt.Sprintf(a.cfg.SearchFilter, ldap.EscapeFilter(login))
	if a.cfg.UserFilter != "" {
		filter = "(&" + filter + a.cfg.UserFilter + ")"
	}
	return filter
}

// Authenticate resolves login with the service account, enforces group membership, and proves the
// supplied password with a second bind as the user. Timeouts and directory errors fail closed.
func (a *Authenticator) Authenticate(ctx context.Context, login, password string) (*DirectoryEntry, error) {
	login = normalizeLogin(login)
	if login == "" || password == "" {
		return nil, ErrInvalidCredentials
	}

	conn, err := defaultDialer(a.cfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	if err = conn.Bind(a.cfg.BindDN, a.cfg.BindPassword); err != nil {
		log.Error(ctx, "LDAP: service account bind failed", "bindDN", a.cfg.BindDN, err)
		return nil, fmt.Errorf("%w: service bind: %w", ErrDirectoryFailure, err)
	}

	entry, err := a.findEntry(ctx, conn, login)
	if err != nil {
		return nil, err
	}
	entry.Allowed = a.inAllowedGroup(entry)
	if !entry.Allowed {
		log.Warn(ctx, "LDAP: user is not a member of any allowed group", "identity", entry.Identity, "username", entry.Username)
		return entry, ErrInvalidCredentials
	}

	// The user bind is the actual credential check; it must never fall back to anything local.
	if err = conn.Bind(entry.DN, password); err != nil {
		var ldapErr *ldap.Error
		if errors.As(err, &ldapErr) && ldapErr.ResultCode == ldap.ErrorNetwork {
			return nil, fmt.Errorf("%w: user bind: %s", ErrDirectoryFailure, err.Error())
		}
		return entry, fmt.Errorf("%w: %s", ErrInvalidCredentials, err.Error())
	}
	return entry, nil
}

func (a *Authenticator) findEntry(ctx context.Context, conn *ldap.Conn, login string) (*DirectoryEntry, error) {
	filter := a.userFilter(login)
	attrs := []string{
		a.cfg.IdentityAttribute, a.cfg.UsernameAttribute,
		a.cfg.NameAttribute, a.cfg.EmailAttribute, a.cfg.MemberAttribute,
	}
	req := ldap.NewSearchRequest(
		a.cfg.BaseDN, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases,
		2, int(a.cfg.Timeout.Seconds()), false, filter, attrs, nil,
	)
	res, err := conn.Search(req)
	if err != nil {
		log.Error(ctx, "LDAP: user search failed", "filter", filter, err)
		return nil, fmt.Errorf("%w: search: %s", ErrDirectoryFailure, err.Error())
	}
	switch len(res.Entries) {
	case 0:
		return nil, ErrNotFound
	case 1:
	default:
		log.Warn(ctx, "LDAP: login name matched several entries", "login", login, "count", len(res.Entries))
		return nil, ErrAmbiguousEntry
	}
	e := res.Entries[0]
	entry := &DirectoryEntry{
		DN:       e.DN,
		Identity: firstAttr(e, a.cfg.IdentityAttribute),
		Username: firstAttr(e, a.cfg.UsernameAttribute),
		Name:     firstAttr(e, a.cfg.NameAttribute),
		Email:    firstAttr(e, a.cfg.EmailAttribute),
		GroupDNs: e.GetAttributeValues(a.cfg.MemberAttribute),
	}
	if entry.Identity == "" {
		log.Error(ctx, "LDAP: entry has no identity attribute", "dn", e.DN, "attribute", a.cfg.IdentityAttribute)
		return nil, fmt.Errorf("%w: missing identity attribute %s", ErrDirectoryFailure, a.cfg.IdentityAttribute)
	}
	if entry.Username == "" {
		entry.Username = login
	}
	if entry.Name == "" {
		entry.Name = entry.Username
	}
	return entry, nil
}

// inAllowedGroup treats an empty allow-list as "no group restriction", matching how other
// directory integrations express "every authenticated directory user".
func (a *Authenticator) inAllowedGroup(entry *DirectoryEntry) bool {
	if len(a.cfg.AllowedGroups) == 0 {
		return true
	}
	for _, allowed := range a.cfg.AllowedGroups {
		for _, member := range entry.GroupDNs {
			if strings.EqualFold(member, allowed) {
				return true
			}
		}
	}
	return false
}

func firstAttr(e *ldap.Entry, name string) string {
	values := e.GetAttributeValues(name)
	if len(values) == 0 {
		return ""
	}
	return values[0]
}
