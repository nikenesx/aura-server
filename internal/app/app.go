package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/nikenesx/aura-server/internal/appointments"
	"github.com/nikenesx/aura-server/internal/audio"
	"github.com/nikenesx/aura-server/internal/auth"
	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/config"
	"github.com/nikenesx/aura-server/internal/health"
	"github.com/nikenesx/aura-server/internal/jobs"
	"github.com/nikenesx/aura-server/internal/llm"
	"github.com/nikenesx/aura-server/internal/server"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/transcribe"
)

func Run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	if err := setupLogger(cfg.LogLevel); err != nil {
		return fmt.Errorf("setup logger: %w", err)
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	db, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return err
	}
	defer db.Close()
	recordings := audio.NewS3(audio.S3Config{
		Endpoint:  cfg.S3Endpoint,
		Region:    cfg.S3Region,
		Bucket:    cfg.S3Bucket,
		AccessKey: cfg.S3AccessKey,
		SecretKey: cfg.S3SecretKey,
		Prefix:    cfg.S3Prefix,
		PathStyle: cfg.S3PathStyle,
	})
	pingCtx, cancelPing := context.WithTimeout(ctx, 15*time.Second)
	err = recordings.Ping(pingCtx)
	cancelPing()
	if err != nil {
		return fmt.Errorf("check S3 bucket %q at %s: %w", cfg.S3Bucket, cfg.S3Endpoint, err)
	}

	authService, err := auth.NewService(db, cfg.SessionTTL)
	if err != nil {
		return fmt.Errorf("setup auth: %w", err)
	}
	created, err := authService.Bootstrap(ctx, cfg.BootstrapUser, cfg.BootstrapPassword)
	if err != nil {
		return fmt.Errorf("create bootstrap account: %w", err)
	}
	if created {
		slog.Warn("created the bootstrap account; replace it before real doctors use the service",
			"username", cfg.BootstrapUser)
	}
	go sweepSessions(ctx, db)
	go sweepUploads(ctx, db, recordings, cfg.UploadTTL)

	asr := transcribe.NewClient(cfg.ASRURL, cfg.ASRTimeout)
	worker := jobs.NewWorker(db, recordings, asr)
	worker.SetAudioURLTTL(cfg.ASRAudioURLTTL)
	healthHandler := &health.Handler{ASROK: asr.Healthy, S3OK: health.Cached(30*time.Second, recordings.Ping)}
	if cfg.LLMURL != "" {
		model := llm.NewClient(cfg.LLMURL, cfg.LLMModel, cfg.LLMTimeout)
		worker.EnableCards(card.NewGenerator(model, card.VetAppointment))
		healthHandler.LLMOK = model.Healthy
	} else {
		slog.Warn("LLM_URL is empty, appointment cards are disabled")
	}
	if err := worker.Start(ctx); err != nil {
		return fmt.Errorf("start worker: %w", err)
	}

	appointmentsHandler := appointments.NewHandler(db, recordings, worker)
	appointmentsHandler.MaxUpload = cfg.MaxUploadBytes
	appointmentsHandler.UploadTimeout = cfg.UploadTimeout
	appointmentsHandler.PartSize = cfg.UploadPartSize
	appointmentsHandler.PartURLTTL = cfg.UploadPartURLTTL
	appointmentsHandler.AudioURLTTL = cfg.AudioURLTTL

	router := server.NewRouter(healthHandler, authService, appointmentsHandler)
	srv := server.New(cfg, router)

	if err := srv.Run(ctx); err != nil {
		return fmt.Errorf("run server: %w", err)
	}

	return nil
}

func sweepSessions(ctx context.Context, db *store.DB) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if err := db.DeleteExpiredSessions(ctx, now); err != nil {
				slog.Warn("sweep sessions", "error", err)
			}
		}
	}
}

// sweepUploads aborts uploads a client started and never finished, so S3 does
// not keep their parts (and bill for them) forever.
func sweepUploads(ctx context.Context, db *store.DB, recordings audio.Store, idle time.Duration) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			stale, err := db.StaleUploads(ctx, now.Add(-idle))
			if err != nil {
				slog.Warn("sweep uploads", "error", err)
				continue
			}
			for _, a := range stale {
				err := recordings.AbortUpload(ctx, a.AudioKey, a.UploadID)
				if err != nil && !errors.Is(err, audio.ErrNoUpload) {
					slog.Warn("abort stale upload", "id", a.ID, "error", err)
					continue
				}
				if err := db.DeleteUploading(ctx, a.ID, ""); err != nil && !errors.Is(err, store.ErrNotFound) {
					slog.Warn("delete stale upload", "id", a.ID, "error", err)
					continue
				}
				slog.Info("aborted stale upload", "id", a.ID)
			}
		}
	}
}

func setupLogger(level string) error {
	var logLevel slog.Level
	if err := logLevel.UnmarshalText([]byte(level)); err != nil {
		return fmt.Errorf("parse log level %q: %w", level, err)
	}

	handler := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})
	slog.SetDefault(slog.New(handler))

	return nil
}
