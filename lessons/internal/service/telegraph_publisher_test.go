package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestTelegraphAPIClientCreateChapterPage(t *testing.T) {
	var sawToken, sawTitle, sawContent bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		sawToken = r.Form.Get("access_token") == "test-token"
		sawTitle = r.Form.Get("title") == "Genesis, chapter 1"
		var content []telegraphNode
		if err := json.Unmarshal([]byte(r.Form.Get("content")), &content); err == nil {
			sawContent = len(content) == 3 && content[0].Tag == "h3" && content[1].Tag == "p"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"url":"https://telegra.ph/genesis-1"}}`))
	}))
	defer server.Close()

	client, err := NewTelegraphAPIClient("test-token", "Lessons", server.Client())
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	client.endpoint = server.URL
	pageURL, err := client.CreateChapterPage(context.Background(), "Genesis, chapter 1", []string{"1. In the beginning", "2. The earth"})
	if err != nil {
		t.Fatalf("create page: %v", err)
	}
	if pageURL != "https://telegra.ph/genesis-1" {
		t.Fatalf("page URL = %q", pageURL)
	}
	if !sawToken || !sawTitle || !sawContent {
		t.Fatalf("request missing expected data: token=%t title=%t content=%t", sawToken, sawTitle, sawContent)
	}
}

func TestTelegraphAPIClientRejectsForeignPageHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"url":"https://evil.example/page"}}`))
	}))
	defer server.Close()
	client, err := NewTelegraphAPIClient("test-token", "", server.Client())
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	client.endpoint = server.URL
	if _, err := client.CreateChapterPage(context.Background(), "Genesis", []string{"1. text"}); err == nil {
		t.Fatal("foreign page host must be rejected")
	}
}

func TestTelegraphAPIClientNeverIncludesTokenInValidationError(t *testing.T) {
	client, err := NewTelegraphAPIClient("test-token", "", nil)
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	_, err = client.CreateChapterPage(context.Background(), strings.Repeat("x", 300), []string{"1. text"})
	if err == nil {
		t.Fatal("expected invalid title error")
	}
	if strings.Contains(err.Error(), url.QueryEscape("test-token")) || strings.Contains(err.Error(), "test-token") {
		t.Fatalf("access token leaked in error: %v", err)
	}
}
