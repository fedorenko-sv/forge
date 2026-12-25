package config

import "testing"

// WP-10: public links — env defaults and the queue URL builder.
func TestPublicLinkDefaults(t *testing.T) {
	t.Setenv("FORGE_PUBLIC_HOST", "")
	t.Setenv("FORGE_PUBLIC_BASE_URL", "")
	c := Load()
	if c.PublicHost != "crl-ws-25" {
		t.Errorf("PublicHost=%q, want crl-ws-25", c.PublicHost)
	}
	if c.PublicBaseURL != "http://crl-ws-25:8095/" {
		t.Errorf("PublicBaseURL=%q", c.PublicBaseURL)
	}
	if got, want := c.ApprovalsQueueURL(), "http://crl-ws-25:8091/approvals"; got != want {
		t.Errorf("ApprovalsQueueURL=%q, want %q", got, want)
	}
}

func TestPublicLinkOverrides(t *testing.T) {
	t.Setenv("FORGE_PUBLIC_HOST", "my-host")
	t.Setenv("FORGE_PUBLIC_BASE_URL", "http://my-host:9095/")
	t.Setenv("FORGE_WEB_ADDR", ":9091")
	c := Load()
	if got, want := c.ApprovalsQueueURL(), "http://my-host:9091/approvals"; got != want {
		t.Errorf("ApprovalsQueueURL=%q, want %q", got, want)
	}
}
