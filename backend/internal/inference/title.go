package inference

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/jsonutil"
	"github.com/yuxincs/loom/backend/internal/metadata"
	"github.com/yuxincs/loom/backend/internal/textutil"
)

func (c *Client) LegacyMetadata() bool { return c.metadata.legacy }
func (c *Client) LocalMetadata() bool  { return !c.metadata.legacy && c.metadata.model == "" }

// Title generates a title locally or with the configured metadata model.
func (c *Client) Title(ctx context.Context, markdown string) (string, error) {
	text := strings.TrimSpace(markdown)
	if text == "" {
		return "Untitled", nil
	}
	if c.LocalMetadata() {
		return metadata.LocalTitle(text)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var result jsonutil.Fields
	if c.metadata.legacy {
		const limit = 8 << 20
		excerpt := textutil.BytePrefix(text, limit)
		for {
			data, _ := json.Marshal(map[string]string{"content": excerpt})
			if len(data) <= limit {
				if err := c.metadata.request(ctx, "title", json.RawMessage(data), &result); err != nil {
					return "", err
				}
				break
			}
			excerpt = textutil.BytePrefix(excerpt, len(excerpt)/2)
		}
	} else {
		content, partial, err := c.metadata.chat(ctx, metadata.TitleRequest(c.metadata.model, text))
		if err != nil {
			return "", err
		}
		if partial {
			return "", errors.New("Truncated title response")
		}
		if json.Unmarshal([]byte(content), &result) != nil {
			return "", errors.New("Invalid title response")
		}
	}
	var title string
	if !result.Read("title", &title) {
		return "", errors.New("Invalid title response")
	}
	title = strings.TrimSpace(title)
	if title == "" || utf8.RuneCountInString(title) > 240 || strings.IndexFunc(title, unicode.IsControl) >= 0 {
		return "", errors.New("Invalid generated title")
	}
	return title, nil
}
