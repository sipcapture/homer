package handlers

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestOauthPickUsername(t *testing.T) {
	if g, w := oauthPickUsername("alice", "a@b.com", "sub1"), "alice"; g != w {
		t.Fatalf("preferred: got %q want %q", g, w)
	}
	if g, w := oauthPickUsername("", "User@Example.COM", ""), "user_example.com"; g != w {
		t.Fatalf("email: got %q want %q", g, w)
	}
	if g := oauthPickUsername("", "", "abc|def"); g != "oidc-abc-def" {
		t.Fatalf("sub: got %q", g)
	}
}

func TestOauthResolveIssuer(t *testing.T) {
	iss, err := oauthResolveIssuer("https://idp.example/realms/corp/", "https://idp.example/realms/corp", "", "")
	if err != nil || iss != "https://idp.example/realms/corp" {
		t.Fatalf("iss=%q err=%v", iss, err)
	}
	_, err = oauthResolveIssuer("https://a.example", "https://b.example", "", "")
	if err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("err=%v", err)
	}
	iss, err = oauthResolveIssuer("", "", "https://configured.example/realms/corp/", "")
	if err != nil || iss != "https://configured.example/realms/corp" {
		t.Fatalf("configured iss=%q err=%v", iss, err)
	}
	got := oauthIssuerFromTokenURL("https://kc.example/realms/corp/protocol/openid-connect/token")
	if got != "https://kc.example/realms/corp" {
		t.Fatalf("keycloak issuer: %q", got)
	}
	got = oauthIssuerFromTokenURL("https://auth.example/application/o/token/")
	if got != "https://auth.example/application/o" {
		t.Fatalf("token issuer: %q", got)
	}
}

func TestOauthJWTPayloadEmailVerified(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://idp.example/realms/corp","sub":"abc","email_verified":true}`))
	claims := oauthJWTPayload("hdr." + payload + ".sig")
	if oauthStringClaim(claims, "sub") != "abc" || !oauthEmailVerified(claims) {
		t.Fatalf("claims=%v", claims)
	}
	if oauthEmailVerified(map[string]interface{}{"email_verified": "false"}) {
		t.Fatal("string false should not verify")
	}
	if oauthEmailVerified(map[string]interface{}{"email_verified": "true"}) != true {
		t.Fatal("string true should verify")
	}
}

func TestOauthMatchAdminGroup(t *testing.T) {
	if !oauthMatchAdminGroup([]string{"a", "Admins"}, []string{"Admins"}) {
		t.Fatal("expected match")
	}
	if oauthMatchAdminGroup([]string{"a"}, []string{"b"}) {
		t.Fatal("unexpected match")
	}
	if !oauthMatchAdminGroup([]string{"VoIP Admin"}, []string{"VoIP Admin"}) {
		t.Fatal("expected match with space in group name")
	}
}

func TestOauthCollectGroups(t *testing.T) {
	prof := map[string]interface{}{
		"groups": []interface{}{
			"plain",
			map[string]interface{}{"name": "VoIP Admin", "pk": "x"},
		},
	}
	got := oauthCollectGroups(prof, "groups")
	if len(got) != 2 || got[0] != "plain" || got[1] != "VoIP Admin" {
		t.Fatalf("groups: got %#v", got)
	}
}
