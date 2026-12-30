package web

import (
	"strings"
	"testing"
)

func TestContentSecurityPolicyAdminSuppressesUmami(t *testing.T) {
	s := &Server{}
	u := &umami{Src: "https://stats.example.org/script.js", WebsiteID: "site-1"}

	pub := s.contentSecurityPolicy(&page{Umami: u})
	if !strings.Contains(pub, "script-src 'self' https://stats.example.org; connect-src 'self' https://stats.example.org;") {
		t.Errorf("public page CSP = %q, want Umami origin in script-src and connect-src", pub)
	}

	admin := s.contentSecurityPolicy(&page{Umami: u, AdminPage: true})
	if strings.Contains(admin, "stats.example.org") {
		t.Errorf("admin page CSP must not allow Umami origin: %q", admin)
	}
	if !strings.Contains(admin, "script-src 'self'; connect-src 'self';") {
		t.Errorf("admin page CSP = %q, want script-src and connect-src restricted to 'self'", admin)
	}
}
