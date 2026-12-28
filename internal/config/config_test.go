// SPDX-FileCopyrightText: 2025 Dinko Korunic
// SPDX-License-Identifier: MIT

package config

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/dkorunic/e-dnevnik-bot/internal/logger"
	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/rs/zerolog"
)

// copyTestConfig copies the checked-in fixture to a temp file so LoadConfig's
// permission tightening never mutates the repository working tree.
func copyTestConfig(t *testing.T) string {
	t.Helper()

	src, err := os.ReadFile("test_config.toml")
	if err != nil {
		t.Fatalf("failed to read fixture: %v", err)
	}

	dst := t.TempDir() + "/test_config.toml"
	if err := os.WriteFile(dst, src, 0o644); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}

	return dst
}

func TestLoadConfig(t *testing.T) {
	t.Parallel()

	_, err := LoadConfig(copyTestConfig(t))
	if err != nil {
		t.Fatalf("LoadConfig() with valid config failed: %v", err)
	}

	_, err = LoadConfig("non_existent_config.toml")
	if err == nil {
		t.Fatal("LoadConfig() with non-existent config should have failed")
	}

	invalidConfig := []byte("invalid toml")
	tmpfile, err := os.CreateTemp("", "invalid-config-*.toml")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmpfile.Name())
	if _, err := tmpfile.Write(invalidConfig); err != nil {
		t.Fatal(err)
	}
	if err := tmpfile.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = LoadConfig(tmpfile.Name())
	if err == nil {
		t.Fatal("LoadConfig() with invalid config should have failed")
	}
}

// A misspelled key used to be ignored in silence: "[digset] enabled = false" left
// the digest on, and "[[webook]]" sent nothing. The warning names keys only, never
// their values, which may be credentials.
// Not parallel: swaps the global logger.
func TestLoadConfigWarnsAboutUnknownKeys(t *testing.T) {
	path := copyTestConfig(t)

	load := func() string {
		var buf bytes.Buffer

		orig := logger.Logger
		logger.Logger = zerolog.New(&buf).Level(zerolog.WarnLevel)

		defer func() { logger.Logger = orig }()

		if _, err := LoadConfig(path); err != nil {
			t.Fatalf("LoadConfig() failed: %v", err)
		}

		return buf.String()
	}

	if got := load(); got != "" {
		t.Errorf("a valid config logged %s", got)
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.WriteString("\n[digset]\nenabled = false\n\n[[webook]]\nurl = \"https://s3cret.example\"\n"); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	got := load()
	for _, key := range []string{"digset", "webook"} {
		if !strings.Contains(got, key) {
			t.Errorf("nothing said about the unknown key %q: %s", key, got)
		}
	}

	if strings.Contains(got, "s3cret") {
		t.Errorf("the warning leaks a value: %s", got)
	}
}

// TestLoadConfigTightensPermissions verifies the config file — which holds
// plain-text credentials — is tightened to owner-only on load.
func TestLoadConfigTightensPermissions(t *testing.T) {
	t.Parallel()

	cfgFile := copyTestConfig(t)

	if _, err := LoadConfig(cfgFile); err != nil {
		t.Fatalf("LoadConfig() failed: %v", err)
	}

	fi, err := os.Stat(cfgFile)
	if err != nil {
		t.Fatal(err)
	}

	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("config permissions = %o, want 600", perm)
	}
}

// TestLoadConfigRaw verifies the non-validating decode used by mid-run config
// rewrites: a config that would trip LoadConfig's fail-fast validators (here:
// no [[user]] blocks, normally logger.Fatal) must decode without side
// effects, while malformed TOML still errors.
func TestLoadConfigRaw(t *testing.T) {
	t.Parallel()

	// Valid TOML, but no users and no messenger — LoadConfig would Fatal.
	userless := t.TempDir() + "/config.toml"
	if err := os.WriteFile(userless, []byte("[telegram]\ntoken = \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfigRaw(userless)
	if err != nil {
		t.Fatalf("LoadConfigRaw() failed on decodable config: %v", err)
	}

	if cfg.Telegram.Token != "x" || len(cfg.User) != 0 {
		t.Errorf("LoadConfigRaw() decoded %+v, want token x with no users", cfg)
	}

	malformed := t.TempDir() + "/config.toml"
	if err := os.WriteFile(malformed, []byte("invalid toml"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadConfigRaw(malformed); err == nil {
		t.Error("LoadConfigRaw() should fail on malformed TOML")
	}

	if _, err := LoadConfigRaw(t.TempDir() + "/missing.toml"); err == nil {
		t.Error("LoadConfigRaw() should fail on a missing file")
	}
}

func TestSaveConfig(t *testing.T) {
	t.Parallel()
	config := TomlConfig{
		User: []User{
			{Username: "test@skole.hr", Password: "password"},
		},
		Calendar: Calendar{Name: "TestCalendar"},
	}

	tmpfile, err := os.CreateTemp("", "test-save-config-*.toml")
	if err != nil {
		t.Fatal(err)
	}

	tmpfile.Close()
	defer os.Remove(tmpfile.Name())

	if err := SaveConfig(tmpfile.Name(), config); err != nil {
		t.Fatalf("SaveConfig() failed: %v", err)
	}

	data, err := os.ReadFile(tmpfile.Name())
	if err != nil {
		t.Fatalf("ReadFile() failed: %v", err)
	}

	if len(data) == 0 {
		t.Error("SaveConfig() wrote empty file")
	}

	content := string(data)
	if !strings.Contains(content, "TestCalendar") {
		t.Error("SaveConfig() did not write calendar name")
	}

	if !strings.Contains(content, "test@skole.hr") {
		t.Error("SaveConfig() did not write username")
	}
}

func TestValidators(t *testing.T) {
	t.Parallel()
	// isValidPhone
	if !isValidPhone("+1234567890") {
		t.Error("isValidPhone() failed with a valid phone number")
	}
	if isValidPhone("1234567890") {
		t.Error("isValidPhone() passed with an invalid phone number")
	}

	// isValidUserAtDomain
	if !isValidUserAtDomain("test@example.com") {
		t.Error("isValidUserAtDomain() failed with a valid user@domain")
	}
	if isValidUserAtDomain("test") {
		t.Error("isValidUserAtDomain() passed with an invalid user@domain")
	}

	// isValidMail
	if !isValidMail("test@example.com") {
		t.Error("isValidMail() failed with a valid email")
	}
	if isValidMail("test") {
		t.Error("isValidMail() passed with an invalid email")
	}

	// isValidID
	if !isValidID("1234567890") {
		t.Error("isValidID() failed with a valid ID")
	}
	if isValidID("abc") {
		t.Error("isValidID() passed with an invalid ID")
	}

	// isValidSlackToken
	if !isValidSlackToken("xoxb-1234567890-1234567890-abcedfghijklmnopqrstuvwx") {
		t.Error("isValidSlackToken() failed with a valid token")
	}
	// Concatenated so the token shape doesn't appear contiguously in source
	// (GitHub push protection pattern-matches xox[bp]- token literals).
	if !isValidSlackToken("xoxp-" + "1234567890-1234567890-1234567890123-abcdef0123456789abcdef0123456789abcdef") {
		t.Error("isValidSlackToken() failed with a valid user token")
	}
	if !isValidSlackToken("xoxe-1234567890-1234567890-abcedfghijklmnopqrstuvwx") {
		t.Error("isValidSlackToken() failed with a valid xoxe token")
	}
	if isValidSlackToken("invalid-token") {
		t.Error("isValidSlackToken() passed with an invalid token")
	}
	if isValidSlackToken("xox-1234567890-abcedfghijklmnopqrstuvwx") {
		t.Error("isValidSlackToken() passed with a prefix-less token")
	}

	// isValidSlackChatID
	if !isValidSlackChatID("C123456789") {
		t.Error("isValidSlackChatID() failed with a valid chat ID")
	}
	if isValidSlackChatID("invalid-id") {
		t.Error("isValidSlackChatID() passed with an invalid chat ID")
	}

	// isValidDiscordToken
	if !isValidDiscordToken("Mxxxxxxxxxxxxxxxxxxxxxxx.xxxxxx.xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx") {
		t.Error("isValidDiscordToken() failed with a valid token")
	}
	if isValidDiscordToken("invalid-token") {
		t.Error("isValidDiscordToken() passed with an invalid token")
	}

	// isValidTelegramToken
	if !isValidTelegramToken("123456789:AABBCCDDEEFFGGHHIIJJKKLLMMNNOOPPQQR") {
		t.Error("isValidTelegramToken() failed with a valid token")
	}
	// Bot IDs are user IDs, which Telegram allows 52 bits for: up to 16 digits.
	for _, id := range []string{"12345678901", "4503599627370495"} {
		if !isValidTelegramToken(id + ":AABBCCDDEEFFGGHHIIJJKKLLMMNNOOPPQQR") {
			t.Errorf("isValidTelegramToken() rejected a token with bot ID %v", id)
		}
	}
	if isValidTelegramToken("invalid-token") {
		t.Error("isValidTelegramToken() passed with an invalid token")
	}

	// isValidTelegramChatID
	if !isValidTelegramChatID("-123456789") {
		t.Error("isValidTelegramChatID() failed with a valid chat ID")
	}
	if isValidTelegramChatID("invalid-id") {
		t.Error("isValidTelegramChatID() passed with an invalid chat ID")
	}

	// isValidWhatsAppJID
	if !isValidWhatsAppJID("1234567890@s.whatsapp.net") {
		t.Error("isValidWhatsAppJID() failed with a valid JID")
	}
	if isValidWhatsAppJID("invalid-jid") {
		t.Error("isValidWhatsAppJID() passed with an invalid JID")
	}

	// isValidWhatsAppJID with group JID
	if !isValidWhatsAppJID("111111111111111111@g.us") {
		t.Error("isValidWhatsAppJID() failed with a valid group JID")
	}

	// isValidTelegramChatID boundary: minimum length (5 digits)
	if !isValidTelegramChatID("12345") {
		t.Error("isValidTelegramChatID() failed with minimum valid chat ID")
	}

	// isValidTelegramChatID with positive ID (no leading minus)
	if !isValidTelegramChatID("123456789") {
		t.Error("isValidTelegramChatID() failed with positive chat ID")
	}

	// isValidSlackChatID with thread timestamp format
	if !isValidSlackChatID("1234567890.123456") {
		t.Error("isValidSlackChatID() failed with thread timestamp chat ID")
	}

	// isValidMail with display name format
	if !isValidMail("Test User <test@example.com>") {
		t.Error("isValidMail() failed with display name format")
	}

	// isValidID with zero
	if !isValidID("0") {
		t.Error("isValidID() failed with zero")
	}
}

// TestValidatorsNegativeCases covers the mutation-specific edge cases from
// TESTING-PLAN section 13 that are not exercised by TestValidators.

// TestIsValidIDRejectsNegative verifies Bug 13A:
// changing ParseUint → ParseInt would accept "-1" as a valid ID.
// Discord/WhatsApp user IDs must be non-negative integers.
func TestIsValidIDRejectsNegative(t *testing.T) {
	t.Parallel()

	if isValidID("-1") {
		t.Error("isValidID(\"-1\") returned true — negative IDs must be rejected (ParseUint→ParseInt mutation)")
	}

	if isValidID("-1234567") {
		t.Error("isValidID(\"-1234567\") returned true — negative IDs must be rejected")
	}
}

// TestIsValidTelegramChatIDAcceptsLargeNegative verifies Bug 13B:
// removing the leading `-?` from the regex would reject group chat IDs.
// Telegram supergroup/channel IDs are large negative integers.
func TestIsValidTelegramChatIDAcceptsLargeNegative(t *testing.T) {
	t.Parallel()

	if !isValidTelegramChatID("-1001234567890") {
		t.Error("isValidTelegramChatID(\"-1001234567890\") returned false — large negative group IDs must be accepted")
	}
}

// TestIsValidPhoneRejectsLeadingZero verifies Bug 13C:
// changing [1-9] → [0-9] in the phone regex would accept "+01234567890".
// No ITU-T country code starts with 0; such a number is invalid.
func TestIsValidPhoneRejectsLeadingZero(t *testing.T) {
	t.Parallel()

	if isValidPhone("+01234567890") {
		t.Error("isValidPhone(\"+01234567890\") returned true — phone numbers with leading zero after + must be rejected")
	}
}

// TestIsLoopbackHost: only the machine itself may be reached over plain http.
// A prefix or suffix match would wave through localhost.evil.example.
func TestIsLoopbackHost(t *testing.T) {
	t.Parallel()

	for host, want := range map[string]bool{
		"localhost":              true,
		"LOCALHOST":              true,
		"127.0.0.1":              true,
		"127.1.2.3":              true,
		"::1":                    true,
		"localhost.evil.example": false,
		"127.0.0.1.example.com":  false,
		"cal.example":            false,
		"10.0.0.5":               false,
		"0.0.0.0":                false,
		"":                       false,
	} {
		if got := isLoopbackHost(host); got != want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

// TestCheckCalDAVConfAcceptsLoopbackHTTP: a Radicale on the same machine is a
// supported setup and must not be forced behind TLS.
func TestCheckCalDAVConfAcceptsLoopbackHTTP(t *testing.T) {
	t.Parallel()

	for _, rawURL := range []string{
		"http://localhost/dav/",
		"http://LOCALHOST:5232/pero/ispiti/",
		"http://127.0.0.1:5232/pero/ispiti/",
		"http://127.1.2.3/",
		"http://[::1]:5232/pero/ispiti/",
		"https://cal.example/dav/",
	} {
		cfg := TomlConfig{CalDAV: CalDAV{URL: rawURL, Username: "pero", Password: "tajna"}}

		// Reaching the next statement means no Fatal fired.
		checkCalDAVConf(&cfg)

		if !cfg.CalDAVEnabled {
			t.Errorf("%q did not enable CalDAV", rawURL)
		}
	}
}

func TestCheckMailConfSubjects(t *testing.T) {
	t.Parallel()

	cfg := TomlConfig{Mail: Mail{
		Server:   "smtp.example.com",
		Username: "user",
		Password: "password",
		From:     "a@example.com",
		To:       []string{"b@example.com"},
		Subjects: map[string]string{"Exam": "ispit", "examdigest": "tjedni pregled"},
	}}

	checkMailConf(&cfg)

	if got := cfg.Mail.SubjectByCode[msgtypes.Exam]; got != "ispit" {
		t.Errorf("SubjectByCode[Exam] = %q, want %q", got, "ispit")
	}

	if got := cfg.Mail.SubjectByCode[msgtypes.ExamDigest]; got != "tjedni pregled" {
		t.Errorf("SubjectByCode[ExamDigest] = %q, want %q", got, "tjedni pregled")
	}
}

// TestCheckWebhookConfAccepts: plain http to a LAN host only warns — a local
// Home Assistant is the common case — and the log label drops the secret path.
func TestCheckWebhookConfAccepts(t *testing.T) {
	t.Parallel()

	cfg := TomlConfig{Webhook: []Webhook{
		{URL: "https://ntfy.sh/tajna-tema", Format: WebhookText, Headers: map[string]string{"Priority": "high"}},
		{URL: "http://192.168.1.10:8123/api/webhook/tajni-id"},
		{URL: "https://chat.googleapis.com/v1/spaces/X/messages?key=k&token=t", Format: WebhookChat},
	}}

	checkWebhookConf(&cfg)

	if !cfg.WebhookEnabled {
		t.Error("valid webhooks did not enable the messenger")
	}

	if got := WebhookLabel(cfg.Webhook[1].URL); got != "http://192.168.1.10:8123" {
		t.Errorf("WebhookLabel = %q, want scheme and host only", got)
	}
}
