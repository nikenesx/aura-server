package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"
)

// Telegram sends messages through a bot to every chat in ChatIDs.
type Telegram struct {
	Token   string
	ChatIDs []string
	BaseURL string
	Client  *http.Client
}

func NewTelegram(token string, chatIDs []string) *Telegram {
	return &Telegram{
		Token:   token,
		ChatIDs: chatIDs,
		BaseURL: "https://api.telegram.org",
		Client:  &http.Client{Timeout: 10 * time.Second},
	}
}

// Notify succeeds when at least one chat got the message.
func (t *Telegram) Notify(ctx context.Context, text string) error {
	var errs []error
	sent := 0
	for _, chat := range t.ChatIDs {
		if err := t.send(ctx, chat, text); err != nil {
			errs = append(errs, fmt.Errorf("chat %s: %w", chat, err))
			continue
		}
		sent++
	}
	if sent == 0 {
		return errors.Join(errs...)
	}
	for _, err := range errs {
		slog.Warn("telegram delivery failed", "error", err)
	}
	return nil
}

func (t *Telegram) send(ctx context.Context, chat, text string) error {
	body, _ := json.Marshal(map[string]any{
		"chat_id":                  chat,
		"text":                     text,
		"disable_web_page_preview": true,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.BaseURL+"/bot"+t.Token+"/sendMessage", bytes.NewReader(body))
	if err != nil {
		return errors.New("build request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.Client.Do(req)
	if err != nil {
		// The URL carries the bot token; never let it reach the logs.
		var ue *url.Error
		if errors.As(err, &ue) {
			return ue.Err
		}
		return errors.New("request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("telegram answered %d: %s", resp.StatusCode, bytes.TrimSpace(detail))
	}
	return nil
}
