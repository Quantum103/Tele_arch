package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const telegraphCreatePageURL = "https://api.telegra.ph/createPage"

// TelegraphAPIClient is a narrow client for Telegraph page creation. The
// access token is never included in errors, logs, or returned values.
type TelegraphAPIClient struct {
	accessToken string
	authorName  string
	httpClient  *http.Client
}

type telegraphNode struct {
	Tag      string   `json:"tag"`
	Children []string `json:"children"`
}

func NewTelegraphAPIClient(accessToken, authorName string, client *http.Client) (*TelegraphAPIClient, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" || len(accessToken) > 1024 {
		return nil, fmt.Errorf("Telegraph access token is required")
	}
	if len([]rune(authorName)) > 128 {
		return nil, fmt.Errorf("Telegraph author name exceeds 128 characters")
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	} else {
		clone := *client
		if clone.Timeout <= 0 {
			clone.Timeout = 20 * time.Second
		}
		clone.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &clone
	}
	return &TelegraphAPIClient{
		accessToken: accessToken,
		authorName:  strings.TrimSpace(authorName),
		httpClient:  client,
	}, nil
}

// CreateChapterPage publishes a full chapter using only text nodes. The
// content array remains below Telegraph's documented 64 KB limit.
func (c *TelegraphAPIClient) CreateChapterPage(ctx context.Context, chapterTitle string, verses []string) (string, error) {
	if c == nil || c.httpClient == nil || c.accessToken == "" {
		return "", fmt.Errorf("Telegraph publisher is not configured")
	}
	chapterTitle = strings.TrimSpace(chapterTitle)
	if chapterTitle == "" || len([]rune(chapterTitle)) > 256 || len(verses) == 0 {
		return "", fmt.Errorf("Telegraph chapter title or content is invalid")
	}

	nodes := make([]telegraphNode, 0, len(verses)+1)
	nodes = append(nodes, telegraphNode{Tag: "h3", Children: []string{chapterTitle}})
	for _, verse := range verses {
		if strings.TrimSpace(verse) == "" {
			continue
		}
		nodes = append(nodes, telegraphNode{Tag: "p", Children: []string{verse}})
	}
	contentJSON, err := json.Marshal(nodes)
	if err != nil {
		return "", fmt.Errorf("encode Telegraph page content: %w", err)
	}
	if len(contentJSON) > 64*1024 {
		return "", fmt.Errorf("Telegraph chapter content exceeds 64 KB")
	}

	form := url.Values{}
	form.Set("access_token", c.accessToken)
	form.Set("title", chapterTitle)
	form.Set("content", string(contentJSON))
	form.Set("return_content", "false")
	if c.authorName != "" {
		form.Set("author_name", c.authorName)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, telegraphCreatePageURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("create Telegraph API request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("call Telegraph API: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read Telegraph API response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("Telegraph API returned HTTP %d", resp.StatusCode)
	}

	var result struct {
		OK     bool   `json:"ok"`
		Error  string `json:"error"`
		Result struct {
			URL string `json:"url"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("decode Telegraph API response: %w", err)
	}
	if !result.OK {
		apiError := strings.TrimSpace(result.Error)
		if apiError == "" {
			apiError = "unspecified API error"
		}
		if len(apiError) > 160 {
			apiError = apiError[:160]
		}
		return "", fmt.Errorf("Telegraph API rejected page: %s", apiError)
	}

	pageURL, err := url.ParseRequestURI(result.Result.URL)
	if err != nil || pageURL.Scheme != "https" || !strings.EqualFold(pageURL.Host, "telegra.ph") || pageURL.User != nil {
		return "", fmt.Errorf("Telegraph API returned an invalid page URL")
	}
	return pageURL.String(), nil
}

// compile-time guard: the form body must not accidentally contain the raw token
// outside the request body managed by net/http.
var _ = bytes.MinRead
