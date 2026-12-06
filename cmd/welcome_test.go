package cmd

import (
	"bytes"
	"strings"
	"testing"

	"ceraa/internal/config"
)

// Defaults are not configuration: only the file on disk counts.
func TestConfigExistsFollowsTheFile(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	if configExists() {
		t.Fatal("configExists with an empty home")
	}
	if err := config.Save(config.DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	if !configExists() {
		t.Fatal("configExists after Save")
	}
}

func TestWelcomeNamesTheFirstCommands(t *testing.T) {
	var buf bytes.Buffer
	printWelcome(&buf)
	for _, want := range []string{"Welcome to Ceraa", "ceraa setup", "ceraa start"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("welcome missing %q:\n%s", want, buf.String())
		}
	}
}

func TestQuickstartNamesTheNextStep(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	var out bytes.Buffer
	cmd := quickstartCmd
	cmd.SetOut(&out)
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "ceraa setup") {
		t.Errorf("quickstart without config = %q", out.String())
	}
}

func TestHasBotToken(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	if hasBotToken() {
		t.Fatal("hasBotToken with nothing configured")
	}
	cfg := config.DefaultConfig()
	cfg.Telegram.BotToken = "123:abc"
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if !hasBotToken() {
		t.Fatal("hasBotToken from the config file")
	}
	t.Setenv("CERAA_HOME", t.TempDir())
	t.Setenv("TELEGRAM_BOT_TOKEN", "456:def")
	if !hasBotToken() {
		t.Fatal("hasBotToken from the environment")
	}
}

func TestMaskTokenHidesTheSecret(t *testing.T) {
	cases := map[string]string{
		"":                    "",
		"123456:ABCDEFGHIJKL": "123456:…IJKL",
		"abcdefgh":            "…efgh",
		"abc":                 "…",
	}
	for in, want := range cases {
		if got := tokenHint(in); got != want {
			t.Errorf("tokenHint(%q) = %q, want %q", in, got, want)
		}
	}
}
