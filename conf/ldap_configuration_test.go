package conf

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func validLDAPOptions() LDAPOptions {
	return LDAPOptions{
		Enabled:           true,
		URL:               "ldap://directory.example.org:389",
		BindDN:            "cn=navidrome,dc=example,dc=org",
		BindPassword:      "service-secret",
		BaseDN:            "dc=example,dc=org",
		SearchFilter:      "(uid=%s)",
		IdentityAttribute: "entryUUID",
		Timeout:           10 * time.Second,
	}
}

var _ = Describe("validateLDAP", func() {
	It("accepts a complete configuration", func() {
		cfg := validLDAPOptions()
		Expect(validateLDAP(&cfg)()).To(Succeed())
	})

	It("skips validation when LDAP is disabled", func() {
		cfg := LDAPOptions{Enabled: false}
		Expect(validateLDAP(&cfg)()).To(Succeed())
	})

	It("accepts an ldaps URL", func() {
		cfg := validLDAPOptions()
		cfg.URL = "ldaps://directory.example.org:636"
		Expect(validateLDAP(&cfg)()).To(Succeed())
	})

	DescribeTable("required fields",
		func(mutate func(*LDAPOptions)) {
			cfg := validLDAPOptions()
			mutate(&cfg)
			Expect(validateLDAP(&cfg)()).ToNot(Succeed())
		},
		Entry("missing URL", func(c *LDAPOptions) { c.URL = "" }),
		Entry("bad scheme", func(c *LDAPOptions) { c.URL = "http://directory.example.org" }),
		Entry("missing host", func(c *LDAPOptions) { c.URL = "ldap:///base" }),
		Entry("missing BindDN", func(c *LDAPOptions) { c.BindDN = "" }),
		Entry("missing BindPassword", func(c *LDAPOptions) { c.BindPassword = "" }),
		Entry("missing BaseDN", func(c *LDAPOptions) { c.BaseDN = "" }),
		Entry("filter without placeholder", func(c *LDAPOptions) { c.SearchFilter = "(uid=hardcoded)" }),
		Entry("missing identity attribute", func(c *LDAPOptions) { c.IdentityAttribute = "" }),
	)
})
