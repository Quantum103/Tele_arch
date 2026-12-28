package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/Quantum103/Tele_arch/lessons/internal/bibletext"
	"github.com/Quantum103/Tele_arch/lessons/internal/domain"
)

const (
	telegraphWorkerPollInterval = 3 * time.Second
	telegraphWorkerLease        = 90 * time.Second
	telegraphWorkerMaxAttempts  = 10
)

type telegraphChapterStore interface {
	EnqueuePublishedTelegraphChapters(context.Context) error
	ClaimTelegraphChapterJob(context.Context, time.Duration) (domain.TelegraphChapterJob, error)
	GetChapter(context.Context, string, int, int) (domain.BibleChapter, error)
	GetTelegraphLink(context.Context, string, int, int, string) (domain.TelegraphChapterLink, error)
	SaveTelegraphLink(context.Context, domain.TelegraphChapterLink) error
	CompleteTelegraphChapterJob(context.Context, domain.TelegraphChapterJob) error
	RetryTelegraphChapterJob(context.Context, domain.TelegraphChapterJob, time.Duration, error) error
	FailTelegraphChapterJob(context.Context, domain.TelegraphChapterJob, error) error
}

type telegraphChapterPublisher interface {
	CreateChapterPage(context.Context, string, []string) (string, error)
}

type telegraphChapterLoader interface {
	GetChapter(context.Context, int, int) (bibletext.Chapter, error)
}

// TelegraphPublishingWorker consumes the durable Lessons-owned queue. Jobs are
// claimed with a database lease; external HTTP work happens after the claim
// transaction commits. The worker never accesses User/Auth tables.
type TelegraphPublishingWorker struct {
	store     telegraphChapterStore
	loader    telegraphChapterLoader
	publisher telegraphChapterPublisher
	logger    *slog.Logger
}

func NewTelegraphPublishingWorker(
	store telegraphChapterStore,
	loader telegraphChapterLoader,
	publisher telegraphChapterPublisher,
	logger *slog.Logger,
) (*TelegraphPublishingWorker, error) {
	if store == nil || loader == nil || publisher == nil {
		return nil, fmt.Errorf("Telegraph worker dependencies are required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &TelegraphPublishingWorker{store: store, loader: loader, publisher: publisher, logger: logger}, nil
}

// Run waits for database readiness, performs an idempotent backfill of all
// published Bible references, then polls the lease-protected queue until ctx
// is cancelled. It is safe to run two instances; the repository limits active
// claims to two and uses FOR UPDATE SKIP LOCKED.
func (w *TelegraphPublishingWorker) Run(ctx context.Context, ready func(context.Context) error) error {
	if w == nil || w.store == nil || w.loader == nil || w.publisher == nil {
		return fmt.Errorf("Telegraph worker is not configured")
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil
		}
		if ready != nil {
			if err := ready(ctx); err != nil {
				w.logger.Warn("Telegraph worker waits for Lessons database readiness", "error", err)
				if !waitForTelegraphWorker(ctx, 5*time.Second) {
					return nil
				}
				continue
			}
		}
		if err := w.store.EnqueuePublishedTelegraphChapters(ctx); err != nil {
			w.logger.Warn("Telegraph worker could not backfill published chapters", "error", err)
			if !waitForTelegraphWorker(ctx, 5*time.Second) {
				return nil
			}
			continue
		}
		break
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil
		}
		job, err := w.store.ClaimTelegraphChapterJob(ctx, telegraphWorkerLease)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				if !waitForTelegraphWorker(ctx, telegraphWorkerPollInterval) {
					return nil
				}
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			w.logger.Warn("Telegraph worker could not claim a job", "error", err)
			if !waitForTelegraphWorker(ctx, 5*time.Second) {
				return nil
			}
			continue
		}

		jobCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		processErr := w.process(jobCtx, job)
		cancel()
		if processErr == nil {
			continue
		}
		if ctx.Err() != nil {
			// Leave the lease to expire. Another worker/process can recover it.
			return nil
		}
		if err := w.retryOrFail(ctx, job, processErr); err != nil {
			// A stale lease is expected when another worker has reclaimed it.
			w.logger.Warn("Telegraph job retry state could not be persisted",
				"job_id", job.ID, "error", err)
		}
	}
}

func (w *TelegraphPublishingWorker) process(ctx context.Context, job domain.TelegraphChapterJob) error {
	// Populate and validate the Bible cache before reading the immutable snapshot.
 if _, err := w.loader.GetChapter(ctx, job.BookID, job.ChapterNumber); err != nil {
  return fmt.Errorf("load Bible chapter from approved sources: %w", err)
 }
 chapter, err := w.store.GetChapter(ctx, job.TranslationCode, job.BookID, job.ChapterNumber)
	if err != nil {
		return fmt.Errorf("load Bible chapter from Lessons cache: %w", err)
	}
	if strings.TrimSpace(chapter.ContentSHA256) == "" {
		return fmt.Errorf("cached Bible chapter has no content hash")
	}

	// A prior worker may have created and persisted this link but lost its
	// acknowledgement. Reusing the hash makes that recovery idempotent.
	_, err := w.store.GetTelegraphLink(
		ctx, job.TranslationCode, job.BookID, job.ChapterNumber, chapter.ContentSHA256,
	)
	if err == nil {
		return w.store.CompleteTelegraphChapterJob(ctx, job)
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("check existing Telegraph link: %w", err)
	}

	verses := make([]string, 0, len(chapter.Verses)+1)
	for _, verse := range chapter.Verses {
		text := strings.TrimSpace(verse.Text)
		if text == "" {
			return fmt.Errorf("Bible chapter contains an empty verse")
		}
		verses = append(verses, fmt.Sprintf("%d. %s", verse.Number, text))
	}
	if chapter.SourceCopyright != nil && strings.TrimSpace(*chapter.SourceCopyright) != "" {
		verses = append(verses, "Источник: "+strings.TrimSpace(*chapter.SourceCopyright))
	}

	title := fmt.Sprintf("%s, глава %d", strings.TrimSpace(chapter.BookName), chapter.ChapterNumber)
	pageURL, err := w.publisher.CreateChapterPage(ctx, title, verses)
	if err != nil {
		return fmt.Errorf("publish chapter to Telegraph: %w", err)
	}
	link := domain.TelegraphChapterLink{
		TranslationCode: job.TranslationCode,
		BookID:          job.BookID,
		ChapterNumber:   job.ChapterNumber,
		ContentSHA256:   chapter.ContentSHA256,
		PageURL:         pageURL,
	}
	if err := w.store.SaveTelegraphLink(ctx, link); err != nil {
		return fmt.Errorf("persist Telegraph link: %w", err)
	}
	if err := w.store.CompleteTelegraphChapterJob(ctx, job); err != nil {
		return fmt.Errorf("acknowledge Telegraph job: %w", err)
	}
	return nil
}

func (w *TelegraphPublishingWorker) retryOrFail(
	ctx context.Context,
	job domain.TelegraphChapterJob,
	cause error,
) error {
	if job.Attempts >= telegraphWorkerMaxAttempts {
		return w.store.FailTelegraphChapterJob(ctx, job, cause)
	}
	delay := 2 * time.Second
	for attempt := 1; attempt < job.Attempts && delay < 15*time.Minute; attempt++ {
		delay *= 2
	}
	if delay > 15*time.Minute {
		delay = 15 * time.Minute
	}
	w.logger.Warn("Telegraph chapter job failed and will be retried",
		"job_id", job.ID, "attempt", job.Attempts, "retry_after", delay, "error", cause)
	return w.store.RetryTelegraphChapterJob(ctx, job, delay, cause)
}

func waitForTelegraphWorker(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
