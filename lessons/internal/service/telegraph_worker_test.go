package service

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/Quantum103/Tele_arch/lessons/internal/bibletext"
	"github.com/Quantum103/Tele_arch/lessons/internal/domain"
)

type fakeTelegraphStore struct {
	chapter       domain.BibleChapter
	link          domain.TelegraphChapterLink
	linkExists    bool
	saved         bool
	completed     bool
	retried       bool
	failed        bool
	getLinkErr    error
}

func (s *fakeTelegraphStore) EnqueuePublishedTelegraphChapters(context.Context) error { return nil }
func (s *fakeTelegraphStore) ClaimTelegraphChapterJob(context.Context, time.Duration) (domain.TelegraphChapterJob, error) {
	return domain.TelegraphChapterJob{}, domain.ErrNotFound
}
func (s *fakeTelegraphStore) GetChapter(context.Context, string, int, int) (domain.BibleChapter, error) {
	return s.chapter, nil
}
func (s *fakeTelegraphStore) GetTelegraphLink(context.Context, string, int, int, string) (domain.TelegraphChapterLink, error) {
	if s.linkExists {
		return s.link, nil
	}
	if s.getLinkErr != nil {
		return domain.TelegraphChapterLink{}, s.getLinkErr
	}
	return domain.TelegraphChapterLink{}, domain.ErrNotFound
}
func (s *fakeTelegraphStore) SaveTelegraphLink(_ context.Context, link domain.TelegraphChapterLink) error {
	s.link = link
	s.saved = true
	return nil
}
func (s *fakeTelegraphStore) CompleteTelegraphChapterJob(context.Context, domain.TelegraphChapterJob) error {
	s.completed = true
	return nil
}
func (s *fakeTelegraphStore) RetryTelegraphChapterJob(context.Context, domain.TelegraphChapterJob, time.Duration, error) error {
	s.retried = true
	return nil
}
func (s *fakeTelegraphStore) FailTelegraphChapterJob(context.Context, domain.TelegraphChapterJob, error) error {
	s.failed = true
	return nil
}

type fakeBibleChapterLoader struct {
	calls int
	err   error
}

func (l *fakeBibleChapterLoader) GetChapter(context.Context, int, int) (bibletext.Chapter, error) {
	l.calls++
	return bibletext.Chapter{}, l.err
}

type fakeTelegraphPublisher struct {
	calls int
	url   string
	err   error
}

func (p *fakeTelegraphPublisher) CreateChapterPage(context.Context, string, []string) (string, error) {
	p.calls++
	return p.url, p.err
}

func TestTelegraphWorkerPublishesAndPersistsOneContentVersion(t *testing.T) {
	store := &fakeTelegraphStore{
		chapter: domain.BibleChapter{
			TranslationCode: "synodal",
			BookID: 1,
			BookName: "Genesis",
			ChapterNumber: 1,
			Verses: []domain.BibleVerse{{Number: 1, Text: "In the beginning"}, {Number: 2, Text: "The earth"}},
			ContentSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		},
	}
	loader := &fakeBibleChapterLoader{}
	publisher := &fakeTelegraphPublisher{url: "https://telegra.ph/genesis-1"}
	worker, err := NewTelegraphPublishingWorker(store, loader, publisher, slog.Default())
	if err != nil {
		t.Fatalf("create worker: %v", err)
	}
	job := domain.TelegraphChapterJob{ID: 7, TranslationCode: "synodal", BookID: 1, ChapterNumber: 1, Attempts: 1, LeaseToken: "lease"}
	if err := worker.process(context.Background(), job); err != nil {
		t.Fatalf("process job: %v", err)
	}
	if loader.calls != 1 || publisher.calls != 1 || !store.saved || !store.completed {
		t.Fatalf("unexpected worker effects: loader=%d publisher=%d saved=%t completed=%t",
			loader.calls, publisher.calls, store.saved, store.completed)
	}
	if store.link.ContentSHA256 != store.chapter.ContentSHA256 || store.link.PageURL != publisher.url {
		t.Fatalf("saved link does not match the chapter snapshot: %+v", store.link)
	}
}

func TestTelegraphWorkerAcknowledgesExistingContentLinkWithoutRepublishing(t *testing.T) {
	store := &fakeTelegraphStore{
		chapter: domain.BibleChapter{
			TranslationCode: "synodal", BookID: 1, BookName: "Genesis", ChapterNumber: 1,
			Verses: []domain.BibleVerse{{Number: 1, Text: "In the beginning"}},
			ContentSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		},
		linkExists: true,
	}
	loader := &fakeBibleChapterLoader{}
	publisher := &fakeTelegraphPublisher{url: "https://telegra.ph/should-not-be-used"}
	worker, err := NewTelegraphPublishingWorker(store, loader, publisher, nil)
	if err != nil {
		t.Fatalf("create worker: %v", err)
	}
	job := domain.TelegraphChapterJob{ID: 8, TranslationCode: "synodal", BookID: 1, ChapterNumber: 1, Attempts: 2, LeaseToken: "lease"}
	if err := worker.process(context.Background(), job); err != nil {
		t.Fatalf("process already published job: %v", err)
	}
	if publisher.calls != 0 || !store.completed {
		t.Fatalf("existing link was not reused: publish calls=%d completed=%t", publisher.calls, store.completed)
	}
}

func TestTelegraphWorkerUsesTerminalFailureAfterMaxAttempts(t *testing.T) {
	store := &fakeTelegraphStore{}
	worker, err := NewTelegraphPublishingWorker(store, &fakeBibleChapterLoader{}, &fakeTelegraphPublisher{}, nil)
	if err != nil {
		t.Fatalf("create worker: %v", err)
	}
	job := domain.TelegraphChapterJob{ID: 9, Attempts: telegraphWorkerMaxAttempts, LeaseToken: "lease"}
	if err := worker.retryOrFail(context.Background(), job, errors.New("permanent failure")); err != nil {
		t.Fatalf("persist terminal failure: %v", err)
	}
	if !store.failed || store.retried {
		t.Fatalf("expected terminal failure, got failed=%t retried=%t", store.failed, store.retried)
	}
}
