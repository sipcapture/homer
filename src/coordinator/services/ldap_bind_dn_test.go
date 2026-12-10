package services

import (
	"testing"

	"github.com/go-ldap/ldap/v3"
)

func TestAnonymousBindDNKeepsTheNameInOneAttribute(t *testing.T) {
	const template = "uid=%s,ou=people,dc=example,dc=com"

	if got := anonymousBindDN(template, "alice"); got != "uid=alice,ou=people,dc=example,dc=com" {
		t.Fatalf("plain name: %q", got)
	}

	for _, name := range []string{
		"svc,ou=services",
		"alice+cn=admin",
		`a\,b`,
		"alice,dc=other,dc=org",
		" alice",
		"#alice",
		`"alice"`,
		"a<b>c;d=e",
	} {
		got := anonymousBindDN(template, name)
		dn, err := ldap.ParseDN(got)
		if err != nil {
			t.Errorf("%q: %q does not parse: %v", name, got, err)
			continue
		}
		if len(dn.RDNs) != 4 {
			t.Errorf("%q: %q has %d RDNs, want the 4 of the template", name, got, len(dn.RDNs))
			continue
		}
		first := dn.RDNs[0].Attributes
		if len(first) != 1 || first[0].Type != "uid" || first[0].Value != name {
			t.Errorf("%q: first RDN of %q is %+v, want uid=<the name>", name, got, first)
		}
	}
}
