package config

import "testing"

func TestLoad_WebhookAsyncFlag(t *testing.T) {
	t.Setenv("ChannelSecret", "secret")
	t.Setenv("ChannelAccessToken", "token")
	t.Setenv("PROJECT_ID", "proj")

	t.Run("default false", func(t *testing.T) {
		t.Setenv("WEBHOOK_ASYNC", "")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.WebhookAsync {
			t.Errorf("expected WebhookAsync=false by default")
		}
	})

	t.Run("enabled true", func(t *testing.T) {
		t.Setenv("WEBHOOK_ASYNC", "true")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !cfg.WebhookAsync {
			t.Errorf("expected WebhookAsync=true when WEBHOOK_ASYNC=true")
		}
	})

	t.Run("explicit false", func(t *testing.T) {
		t.Setenv("WEBHOOK_ASYNC", "false")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.WebhookAsync {
			t.Errorf("expected WebhookAsync=false when WEBHOOK_ASYNC=false")
		}
	})
}

func TestLoad_VerificationOverrides(t *testing.T) {
	t.Setenv("ChannelSecret", "secret")
	t.Setenv("ChannelAccessToken", "token")
	t.Setenv("PROJECT_ID", "proj")

	t.Run("defaults are production values", func(t *testing.T) {
		t.Setenv("LINE_API_ENDPOINT", "")
		t.Setenv("LINE_API_DATA_ENDPOINT", "")
		t.Setenv("NAMECARD_MEMORY_ONLY", "")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.LineAPIEndpoint != "" || cfg.LineDataAPIEndpoint != "" || cfg.MemoryOnly {
			t.Errorf("overrides must be off by default, got %+v", cfg)
		}
	})

	t.Run("overrides are read", func(t *testing.T) {
		t.Setenv("LINE_API_ENDPOINT", "http://127.0.0.1:1")
		t.Setenv("LINE_API_DATA_ENDPOINT", "http://127.0.0.1:2")
		t.Setenv("NAMECARD_MEMORY_ONLY", "1")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.LineAPIEndpoint != "http://127.0.0.1:1" || cfg.LineDataAPIEndpoint != "http://127.0.0.1:2" || !cfg.MemoryOnly {
			t.Errorf("overrides not loaded: %+v", cfg)
		}
	})
}
