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
