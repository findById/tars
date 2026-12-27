package config_test

import (
	"strings"
	"testing"

	"tars/internal/config"
)

func TestRedactSecrets(t *testing.T) {
	raw := `Authorization: Bearer supersecret123456, key=sk-abcdefgh123456, {"api_key": "my-secret-val"}, token=tok_987654321`
	redacted := config.Redact(raw, "customSecretValue")
	for _, leak := range []string{"supersecret123456", "sk-abcdefgh123456", "my-secret-val", "tok_987654321"} {
		if strings.Contains(redacted, leak) {
			t.Fatalf("secret leaked in redacted string: %s (got %s)", leak, redacted)
		}
	}
}

func TestSanitizedEnvStripsCoreSecretsAndHonorsAllowlist(t *testing.T) {
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "sk-core-secret-do-not-leak")
	t.Setenv("TARS_SIRI_TOKEN", "siri-secret-do-not-leak")
	t.Setenv("TARS_BRIDGE_TOKEN", "bridge-secret-do-not-leak")
	t.Setenv("HA_TOKEN", "allowed-plugin-token")

	env := config.SanitizedEnv([]string{"HA_TOKEN"}, map[string]string{"CUSTOM_FLAG": "1"})
	joined := strings.Join(env, "\n")

	for _, forbidden := range []string{"sk-core-secret-do-not-leak", "siri-secret-do-not-leak", "bridge-secret-do-not-leak"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("core secret leaked into sanitized subprocess env: %s", forbidden)
		}
	}
	if !strings.Contains(joined, "HA_TOKEN=allowed-plugin-token") {
		t.Fatalf("expected allowlisted HA_TOKEN in sanitized env, got:\n%s", joined)
	}
	if !strings.Contains(joined, "CUSTOM_FLAG=1") {
		t.Fatalf("expected extra CUSTOM_FLAG in sanitized env, got:\n%s", joined)
	}
}
