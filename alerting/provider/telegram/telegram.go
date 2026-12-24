package telegram

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"gopkg.in/yaml.v3"
)

const ApiURL = "https://api.telegram.org"

var (
	ErrTokenNotSet            = errors.New("token not set")
	ErrIDNotSet               = errors.New("id not set")
	ErrDuplicateGroupOverride = errors.New("duplicate group override")
)

type Config struct {
	Token   string `yaml:"token"`
	ID      string `yaml:"id"`
	TopicID string `yaml:"topic-id,omitempty"`
	ApiUrl  string `yaml:"api-url"`

	ClientConfig *client.Config `yaml:"client,omitempty"`
}

func (cfg *Config) Validate() error {
	if len(cfg.ApiUrl) == 0 {
		cfg.ApiUrl = ApiURL
	}
	if len(cfg.Token) == 0 {
		return ErrTokenNotSet
	}
	if len(cfg.ID) == 0 {
		return ErrIDNotSet
	}
	return nil
}

func (cfg *Config) Merge(override *Config) {
	if override.ClientConfig != nil {
		cfg.ClientConfig = override.ClientConfig
	}
	if len(override.Token) > 0 {
		cfg.Token = override.Token
	}
	if len(override.ID) > 0 {
		cfg.ID = override.ID
	}
	if len(override.TopicID) > 0 {
		cfg.TopicID = override.TopicID
	}
	if len(override.ApiUrl) > 0 {
		cfg.ApiUrl = override.ApiUrl
	}
}

// AlertProvider is the configuration necessary for sending an alert using Telegram
type AlertProvider struct {
	DefaultConfig Config `yaml:",inline"`

	// DefaultAlert is the default alert configuration to use for endpoints with an alert of the appropriate type
	DefaultAlert *alert.Alert `yaml:"default-alert,omitempty"`

	// Overrides is a list of overrides that may be prioritized over the default configuration
	Overrides []*Override `yaml:"overrides,omitempty"`
}

// Override is a configuration that may be prioritized over the default configuration
type Override struct {
	Group  string `yaml:"group"`
	Config `yaml:",inline"`
}

// Validate the provider's configuration
func (provider *AlertProvider) Validate() error {
	registeredGroups := make(map[string]bool)
	if provider.Overrides != nil {
		for _, override := range provider.Overrides {
			if isAlreadyRegistered := registeredGroups[override.Group]; isAlreadyRegistered || override.Group == "" {
				return ErrDuplicateGroupOverride
			}
			registeredGroups[override.Group] = true
		}
	}
	return provider.DefaultConfig.Validate()
}

// Send an alert using the provider
func (provider *AlertProvider) Send(ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) error {
	cfg, err := provider.GetConfig(ep.Group, alert)
	if err != nil {
		return err
	}
	buffer := bytes.NewBuffer(provider.buildRequestBody(cfg, ep, alert, result, resolved))
	request, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/bot%s/sendMessage", cfg.ApiUrl, cfg.Token), buffer)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.GetHTTPClient(cfg.ClientConfig).Do(request)
	if err != nil {
		return redactTokenFromError(err, cfg.Token)
	}
	defer response.Body.Close()
	if response.StatusCode > 399 {
		body, _ := io.ReadAll(response.Body)
		return fmt.Errorf("call to provider alert returned status code %d: %s", response.StatusCode, string(body))
	}
	return err
}

// redactTokenFromError replaces the bot token in a *url.Error's URL (and its
// message string) so the token is never exposed in log output.
func redactTokenFromError(err error, token string) error {
	if token == "" {
		return err
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		urlErr.URL = strings.ReplaceAll(urlErr.URL, token, "<redacted>")
		return urlErr
	}
	return err
}

// maxErrorsLength is the maximum length in bytes of the errors in a message, which keeps the message
// well below Telegram's limit of 4096 characters
const maxErrorsLength = 1500

type Body struct {
	ChatID    string `json:"chat_id"`
	Text      string `json:"text"`
	ParseMode string `json:"parse_mode"`
	TopicID   string `json:"message_thread_id,omitempty"`
}

// buildRequestBody builds the request body for the provider
func (provider *AlertProvider) buildRequestBody(cfg *Config, ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) []byte {
	bodyAsJSON, _ := json.Marshal(Body{
		ChatID:    cfg.ID,
		Text:      formatMessage(ep, alert, result, resolved),
		ParseMode: "HTML",
		TopicID:   cfg.TopicID,
	})
	return bodyAsJSON
}

func formatMessage(ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) string {
	var text strings.Builder
	name := html.EscapeString(ep.DisplayName())
	text.WriteString("⛑ <b>Gatus</b> \n")
	if resolved {
		fmt.Fprintf(&text, "An alert for <b>%s</b> has been resolved:\n—\n    <i>healthcheck passing successfully %d time(s) in a row</i>\n—  ", name, alert.SuccessThreshold)
	} else {
		fmt.Fprintf(&text, "An alert for <b>%s</b> has been triggered:\n—\n    <i>healthcheck failed %d time(s) in a row</i>\n—  ", name, alert.FailureThreshold)
	}
	if description := alert.GetDescription(); description != "" {
		fmt.Fprintf(&text, " \n<b>Description</b> \n%s  \n", formatDescription(description))
	}
	if len(result.ConditionResults) > 0 {
		text.WriteString("\n<b>Condition results</b>\n")
		for _, condition := range result.ConditionResults {
			prefix := "❌"
			if condition.Success {
				prefix = "✅"
			}
			fmt.Fprintf(&text, "%s - <code>%s</code>\n", prefix, html.EscapeString(condition.Condition))
		}
	}
	if !resolved && len(result.Errors) > 0 {
		if len(result.ConditionResults) == 0 {
			text.WriteByte('\n')
		}
		fmt.Fprintf(&text, "<b>Errors</b>\n<pre>%s\n</pre>\n", formatErrors(result.Errors))
	}
	return text.String()
}

// formatDescription translates Telegram's legacy Markdown in configured descriptions.
// Entities cannot nest. Consume each span before looking for another delimiter,
// so underscores inside link labels, URLs and code stay literal.
// https://core.telegram.org/bots/api#markdown-style
func formatDescription(description string) string {
	var out strings.Builder
	escaped := html.EscapeString(description)
	text := escaped
	for {
		i := strings.IndexAny(text, "*_`[")
		if i < 0 {
			break
		}
		out.WriteString(text[:i])
		text = text[i:]
		open, end := text[:1], text[:1]
		if open == "[" {
			end = "]"
		} else if strings.HasPrefix(text, "```") {
			open, end = "```", "```"
		}
		content, rest, ok := strings.Cut(text[len(open):], end)
		if !ok {
			return escaped // Keep malformed descriptions readable.
		}
		switch open {
		case "*":
			fmt.Fprintf(&out, "<b>%s</b>", content)
		case "_":
			fmt.Fprintf(&out, "<i>%s</i>", content)
		case "`":
			fmt.Fprintf(&out, "<code>%s</code>", content)
		case "```":
			out.WriteString(formatPre(content))
		case "[":
			target, linked := strings.CutPrefix(rest, "(")
			if !linked {
				// Legacy Markdown uses the bracketed text as the label.
				out.WriteString(content)
				break
			}
			href, tail, closed := strings.Cut(target, ")")
			if !closed {
				return escaped
			}
			fmt.Fprintf(&out, `<a href="%s">%s</a>`, href, content)
			rest = tail
		}
		text = rest
	}
	out.WriteString(text)
	return out.String()
}

// Telegram skips one opening line break and preserves the rest of the code.
func formatPre(code string) string {
	if i := strings.IndexAny(code, " \t\r\n`"); i >= 0 && code[i] != '`' {
		lang := code[:i]
		code = strings.TrimPrefix(strings.TrimPrefix(code[i:], "\r"), "\n")
		if lang != "" {
			return `<pre><code class="language-` + lang + `">` + code + "</code></pre>"
		}
	}
	return "<pre>" + code + "</pre>"
}

// Truncate before escaping to avoid cutting through an HTML entity.
func formatErrors(errs []string) string {
	formattedErrors := strings.Join(errs, "\n")
	if len(formattedErrors) > maxErrorsLength {
		// The cut may split a multi-byte character, ToValidUTF8 drops the incomplete rest
		formattedErrors = strings.ToValidUTF8(formattedErrors[:maxErrorsLength], "") + "…"
	}
	return html.EscapeString(formattedErrors)
}

// GetDefaultAlert returns the provider's default alert configuration
func (provider *AlertProvider) GetDefaultAlert() *alert.Alert {
	return provider.DefaultAlert
}

// GetConfig returns the configuration for the provider with the overrides applied
func (provider *AlertProvider) GetConfig(group string, alert *alert.Alert) (*Config, error) {
	cfg := provider.DefaultConfig
	// Handle group overrides
	if provider.Overrides != nil {
		for _, override := range provider.Overrides {
			if group == override.Group {
				cfg.Merge(&override.Config)
				break
			}
		}
	}
	// Handle alert overrides
	if len(alert.ProviderOverride) != 0 {
		overrideConfig := Config{}
		if err := yaml.Unmarshal(alert.ProviderOverrideAsBytes(), &overrideConfig); err != nil {
			return nil, err
		}
		cfg.Merge(&overrideConfig)
	}
	// Validate the configuration
	err := cfg.Validate()
	return &cfg, err
}

// ValidateOverrides validates the alert's provider override and, if present, the group override
func (provider *AlertProvider) ValidateOverrides(group string, alert *alert.Alert) error {
	_, err := provider.GetConfig(group, alert)
	return err
}
