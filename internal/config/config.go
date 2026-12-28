// SPDX-FileCopyrightText: 2022 Dinko Korunic
// SPDX-License-Identifier: MIT

package config

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/dkorunic/e-dnevnik-bot/internal/logger"
	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/google/renameio/v2/maybe"
	"golang.org/x/net/http/httpguts"
)

// LoadConfig decodes the TOML config and enables each messenger whose block
// validates. Fatal on an invalid block, or when none is enabled.
//
// The file holds plain-text credentials, so it is tightened to 0600 best-effort:
// an accidental 0644 must not leave tokens group- or world-readable.
func LoadConfig(file string) (TomlConfig, error) {
	var config TomlConfig

	md, err := toml.DecodeFile(file, &config)
	if err != nil {
		return config, fmt.Errorf("failed to parse config file %s: %w", file, err)
	}

	// A typo would otherwise leave a setting, or a whole messenger, at its default
	// in silence.
	if unknown := md.Undecoded(); len(unknown) > 0 {
		logger.Warn().Msgf("Configuration: ignoring unknown keys, check for typos: %v", unknown)
	}

	// Warn and continue: read-only fs, foreign owner.
	if err := os.Chmod(file, 0o600); err != nil {
		logger.Warn().Msgf("Unable to tighten permissions on config file %q to 0600: %v", file, err)
	}

	checkUserConf(&config)
	checkDiscordConf(&config)
	checkTelegramConf(&config)
	checkSlackConf(&config)
	checkMailConf(&config)
	checkCalendarConf(&config)
	checkCalDAVConf(&config)
	checkWhatsAppConf(&config)
	checkWebhookConf(&config)
	checkDigestConf(&config)

	noMessengerEnabled := !config.WhatsAppEnabled &&
		!config.DiscordEnabled &&
		!config.TelegramEnabled &&
		!config.SlackEnabled &&
		!config.MailEnabled &&
		!config.CalendarEnabled &&
		!config.CalDAVEnabled &&
		!config.WebhookEnabled
	if noMessengerEnabled {
		logger.Fatal().Msg("Configuration error: no messenger enabled")
	}

	return config, nil
}

// SaveConfig atomically writes config as 0600 TOML.
func SaveConfig(file string, config TomlConfig) error {
	buf := new(bytes.Buffer)
	if err := toml.NewEncoder(buf).Encode(config); err != nil {
		return err
	}

	if err := maybe.WriteFile(file, buf.Bytes(), 0o600); err != nil {
		return err
	}

	return nil
}

// LoadConfigRaw decodes without validation, for the in-place rewrites that run
// from messenger goroutines mid-cycle. LoadConfig's fail-fast Fatal would
// os.Exit there, bypassing graceful shutdown and queue writes.
//
// Startup must use LoadConfig, never this.
func LoadConfigRaw(file string) (TomlConfig, error) {
	var config TomlConfig
	if _, err := toml.DecodeFile(file, &config); err != nil {
		return config, fmt.Errorf("failed to parse config file %s: %w", file, err)
	}

	return config, nil
}

// checkWhatsAppConf validates the WhatsApp block and sorts groups for binary
// search. Fatal on any invalid entry.
func checkWhatsAppConf(config *TomlConfig) {
	if len(config.WhatsApp.UserIDs) > 0 || len(config.WhatsApp.Groups) > 0 {
		if config.WhatsApp.PhoneNumber != "" && !isValidPhone(config.WhatsApp.PhoneNumber) {
			logger.Fatal().Msgf("WhatsApp phone number %s is not in international format",
				config.WhatsApp.PhoneNumber)
		}

		for _, u := range config.WhatsApp.UserIDs {
			if !isValidWhatsAppJID(u) {
				logger.Fatal().Msgf("Configuration error: WhatsApp User ID %v is not valid", u)
			}
		}

		for _, g := range config.WhatsApp.Groups {
			if g == "" {
				logger.Fatal().Msg("Configuration error: empty WhatsApp group name")
			}
		}

		// After the validators, so a Fatal leaves the error as the last line.
		logger.Info().Msg("Configuration: Whatsapp messenger enabled (pending check during initialization)")

		// filterGroupsByName binary-searches this.
		slices.SortFunc(config.WhatsApp.Groups, strings.Compare)

		config.WhatsAppEnabled = true
	}
}

// checkCalendarConf enables Calendar when a name is set.
func checkCalendarConf(config *TomlConfig) {
	if config.Calendar.Name != "" {
		logger.Info().Msg("Configuration: Google Calendar messenger enabled")

		config.CalendarEnabled = true
	}
}

// checkCalDAVConf validates the CalDAV block. Fatal on any invalid entry.
//
// Basic auth rides every request, so plain http is allowed only to loopback.
// The URL is logged redacted or not at all: users paste credentials into it.
// Rejecting unparseable URLs here also keeps the messenger from logging one.
func checkCalDAVConf(config *TomlConfig) {
	if config.CalDAV.URL == "" {
		return
	}

	u, err := url.Parse(config.CalDAV.URL)
	if err != nil {
		logger.Fatal().Msg("Configuration error: CalDAV url is not a valid URL")

		return
	}

	if u.User != nil {
		logger.Fatal().Msgf("Configuration error: CalDAV url %v must not embed credentials; use username and password",
			u.Redacted())
	}

	if u.Hostname() == "" {
		logger.Fatal().Msgf("Configuration error: CalDAV url %v has no host", u.Redacted())
	}

	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			logger.Fatal().Msgf("Configuration error: CalDAV url %v must use https; plain http is allowed only for localhost",
				u.Redacted())
		}
	default:
		logger.Fatal().Msgf("Configuration error: CalDAV url %v must use https", u.Redacted())
	}

	if config.CalDAV.Username == "" {
		logger.Fatal().Msg("Configuration error: CalDAV username not defined")
	}

	if config.CalDAV.Password == "" {
		logger.Fatal().Msg("Configuration error: CalDAV password not defined")
	}

	// After the validators, so a Fatal leaves the error as the last line.
	logger.Info().Msg("Configuration: CalDAV messenger enabled")

	config.CalDAVEnabled = true
}

// checkMailConf validates the mail block. Fatal on any invalid entry.
func checkMailConf(config *TomlConfig) {
	if config.Mail.Server != "" {
		if len(config.Mail.To) == 0 {
			logger.Fatal().Msg("Configuration error: no mail to addresses defined")
		}

		// Mandatory, unlike Subject: go-mail rejects an empty address, and
		// processMail would poison-drop every recipient for it, losing alerts
		// dedup has already flagged.
		if config.Mail.From == "" {
			logger.Fatal().Msg("Configuration error: no mail from address defined")
		}

		if !isValidMail(config.Mail.From) {
			logger.Fatal().Msgf("Configuration error: mail from %v is not in mail format", config.Mail.From)
		}

		checkMailPort(config.Mail.Port)

		checkMailSubjects(&config.Mail)

		for _, t := range config.Mail.To {
			if !isValidMail(t) {
				logger.Fatal().Msgf("Configuration error: mail to %v is not in mail format", t)
			}
		}

		checkMailLogin(&config.Mail)

		// After the validators, so a Fatal leaves the error as the last line.
		logger.Info().Msg("Configuration: mail messenger enabled")

		config.MailEnabled = true
	}
}

// checkMailLogin requires credentials: the client always uses SMTP AUTH, so
// without them every send fails and alerts queue until they expire.
func checkMailLogin(m *Mail) {
	if m.Username == "" || m.Password == "" {
		logger.Fatal().Msg("Configuration error: mail username and password are both required")
	}
}

// checkMailSubjects resolves [mail.subjects] keys to event codes. Fatal on an
// unknown key, so a typo can't silently fall back to the default subject, and
// on keys differing only in case, whose winner map order would pick at random.
func checkMailSubjects(m *Mail) {
	m.SubjectByCode = make(map[msgtypes.EventCode]string, len(m.Subjects))

	for name, s := range m.Subjects {
		code, ok := msgtypes.EventCodeNames[strings.ToLower(name)]
		if !ok {
			logger.Fatal().Msgf("Configuration error: unknown mail subjects key %q", name)
		}

		if _, dup := m.SubjectByCode[code]; dup {
			logger.Fatal().Msgf("Configuration error: mail subjects key %q is set more than once", strings.ToLower(name))
		}

		m.SubjectByCode[code] = s
	}
}

// checkMailPort rejects a malformed port at load rather than let the first send
// fail hours later. Empty defers to mail.go's 587 default.
func checkMailPort(port string) {
	if port == "" {
		return
	}

	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 1 || portNum > 65535 {
		logger.Fatal().Msgf("Configuration error: mail port %q is not a valid TCP port (1-65535)", port)
	}
}

// checkSlackConf validates the Slack block. Fatal on any invalid entry.
func checkSlackConf(config *TomlConfig) {
	if config.Slack.Token != "" {
		if !isValidSlackToken(config.Slack.Token) {
			logger.Fatal().Msgf("Configuration error: Slack token %v... is not valid", config.Slack.Token[:min(8, len(config.Slack.Token))])
		}

		if len(config.Slack.ChatIDs) == 0 {
			logger.Fatal().Msg("Configuration error: Slack chat IDs not defined")
		}

		for _, c := range config.Slack.ChatIDs {
			if !isValidSlackChatID(c) {
				logger.Fatal().Msgf("Configuration error: Slack chat ID %v is not valid", c)
			}
		}

		logger.Info().Msg("Configuration: Slack messenger enabled")

		config.SlackEnabled = true
	}
}

// checkTelegramConf validates the Telegram block. Fatal on any invalid entry.
func checkTelegramConf(config *TomlConfig) {
	if config.Telegram.Token != "" {
		if !isValidTelegramToken(config.Telegram.Token) {
			logger.Fatal().Msgf("Configuration error: Telegram token %v... is not valid", config.Telegram.Token[:min(8, len(config.Telegram.Token))])
		}

		if len(config.Telegram.ChatIDs) == 0 {
			logger.Fatal().Msg("Configuration error: Telegram chat IDs not defined")
		}

		for _, c := range config.Telegram.ChatIDs {
			if !isValidTelegramChatID(c) {
				logger.Fatal().Msgf("Configuration error: Telegram chat ID %v is not valid", c)
			}
		}

		logger.Info().Msg("Configuration: Telegram messenger enabled")

		config.TelegramEnabled = true
	}
}

// checkDiscordConf validates the Discord block. Fatal on any invalid entry.
func checkDiscordConf(config *TomlConfig) {
	if config.Discord.Token != "" {
		if !isValidDiscordToken(config.Discord.Token) {
			logger.Fatal().Msgf("Configuration error: Discord token %v... is not valid", config.Discord.Token[:min(8, len(config.Discord.Token))])
		}

		if len(config.Discord.UserIDs) == 0 {
			logger.Fatal().Msg("Configuration error: Discord User IDs not defined")
		}

		for _, u := range config.Discord.UserIDs {
			if !isValidID(u) {
				logger.Fatal().Msgf("Configuration error: Discord User ID %v is not valid", u)
			}
		}

		logger.Info().Msg("Configuration: Discord messenger enabled")

		config.DiscordEnabled = true
	}
}

// checkUserConf requires at least one [[user]], each with a username and
// password in User@domain form and no duplicates. A non-@skole.hr domain only
// warns.
func checkUserConf(config *TomlConfig) {
	if len(config.User) == 0 {
		logger.Fatal().Msg("Configuration error: No users defined")
	}

	// Duplicates cost a redundant login.
	seen := make(map[string]struct{}, len(config.User))

	for _, u := range config.User {
		if u.Username == "" || u.Password == "" {
			logger.Fatal().Msgf("Configuration error: user entry requires both username and password (username: %q)",
				u.Username)
		}

		if !isValidUserAtDomain(u.Username) {
			logger.Fatal().Msgf("Configuration error: username not in proper User@domain format: %v", u.Username)
		}

		if !strings.HasSuffix(strings.ToLower(u.Username), "@skole.hr") {
			logger.Warn().Msgf("Configuration issue: username not ending with @skole.hr: %v", u.Username)
		}

		// Case-folded: AAI usernames are e-mail addresses, so case variants
		// log in as the same account, while dedup hashes the username as
		// written and would alert every event twice.
		key := strings.ToLower(u.Username)
		if _, dup := seen[key]; dup {
			logger.Fatal().Msgf("Configuration error: duplicate [[user]] block for username %v", u.Username)
		}

		seen[key] = struct{}{}
	}
}

// Webhook formats; empty means WebhookJSON.
const (
	WebhookJSON = "json"
	WebhookText = "text"
	WebhookChat = "chat" // {"text": …}: Google Chat, Mattermost, Rocket.Chat incoming webhooks
)

// WebhookLabel names a webhook URL for logs by scheme and host alone: the path
// and query routinely carry the secret (a Discord or Home Assistant webhook ID,
// an ntfy topic).
func WebhookLabel(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "webhook"
	}

	return u.Scheme + "://" + u.Host
}

// checkWebhookConf validates every [[webhook]]. Fatal on any invalid entry.
//
// Unlike CalDAV, plain http to a LAN host is allowed: a local Home Assistant is
// the common case. It only warns, since alerts carry children's grades.
// Duplicate URLs are rejected because a URL is its recipient ID in
// SkipRecipients.
func checkWebhookConf(config *TomlConfig) {
	if len(config.Webhook) == 0 {
		return
	}

	seen := make(map[string]struct{}, len(config.Webhook))

	for i, w := range config.Webhook {
		u, err := url.Parse(w.URL)
		if err != nil || u.Hostname() == "" {
			logger.Fatal().Msgf("Configuration error: webhook #%d url is not a valid URL with a host", i+1)

			return
		}

		label := WebhookLabel(w.URL)

		switch u.Scheme {
		case "https":
		case "http":
			if !isLoopbackHost(u.Hostname()) {
				logger.Warn().Msgf("Configuration: webhook %v uses plain http; alerts will cross the network unencrypted", label)
			}
		default:
			logger.Fatal().Msgf("Configuration error: webhook %v must use http or https", label)
		}

		if _, dup := seen[w.URL]; dup {
			logger.Fatal().Msgf("Configuration error: webhook %v is listed twice", label)
		}

		seen[w.URL] = struct{}{}

		if w.Format != "" && w.Format != WebhookJSON && w.Format != WebhookText && w.Format != WebhookChat {
			logger.Fatal().Msgf("Configuration error: webhook %v format %q must be %q, %q or %q",
				label, w.Format, WebhookJSON, WebhookText, WebhookChat)
		}

		// Caught here, not at send time, where the transport's rejection would
		// read as a send failure and requeue every cycle.
		for k, v := range w.Headers {
			if !httpguts.ValidHeaderFieldName(k) || !httpguts.ValidHeaderFieldValue(v) {
				logger.Fatal().Msgf("Configuration error: webhook %v header %q is not a valid HTTP header", label, k)
			}
		}
	}

	logger.Info().Msgf("Configuration: webhook messenger enabled (%d endpoints)", len(config.Webhook))

	config.WebhookEnabled = true
}
