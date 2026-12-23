package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/nikenesx/aura-server/internal/admin"
	"github.com/nikenesx/aura-server/internal/alerts"
	"github.com/nikenesx/aura-server/internal/appointments"
	"github.com/nikenesx/aura-server/internal/audio"
	"github.com/nikenesx/aura-server/internal/auth"
	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/config"
	"github.com/nikenesx/aura-server/internal/gpustats"
	"github.com/nikenesx/aura-server/internal/health"
	"github.com/nikenesx/aura-server/internal/jobs"
	"github.com/nikenesx/aura-server/internal/llm"
	"github.com/nikenesx/aura-server/internal/patients"
	"github.com/nikenesx/aura-server/internal/review"
	"github.com/nikenesx/aura-server/internal/secretbox"
	"github.com/nikenesx/aura-server/internal/server"
	"github.com/nikenesx/aura-server/internal/settings"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/transcribe"
	"github.com/nikenesx/aura-server/internal/vetmanager"
)

func Run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	if err := setupLogger(cfg.LogLevel); err != nil {
		return fmt.Errorf("setup logger: %w", err)
	}

	// ctx drives the background work (worker, sweepers). It is cancelled only
	// after the HTTP server has stopped, so requests in flight can still finish.
	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	db, err := store.Open(ctx, cfg.DatabaseURL, store.PoolOptions{MaxConns: cfg.DBMaxConns})
	if err != nil {
		return fmt.Errorf("connect to the database: %w", err)
	}
	// The pool is closed last, once the worker and the sweepers are done with it.
	defer db.Close()
	if err := db.CheckSchema(ctx); err != nil {
		return err
	}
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
	var background sync.WaitGroup
	background.Add(2)
	go func() { defer background.Done(); sweepSessions(ctx, db) }()
	go func() { defer background.Done(); sweepUploads(ctx, db, recordings, cfg.UploadTTL) }()

	asr := transcribe.NewClient(cfg.ASRURL, cfg.ASRTimeout)
	worker := jobs.NewWorker(db, recordings, asr)
	worker.SetAudioURLTTL(cfg.ASRAudioURLTTL)
	worker.SetDownGiveUp(cfg.ASRWaitMax)
	healthHandler := &health.Handler{
		DBOK: func(ctx context.Context) bool {
			ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			return db.Ping(ctx) == nil
		},
		ASROK: asr.Healthy,
		S3OK:  health.Cached(30*time.Second, recordings.Ping),
	}
	var layout appointments.Layouter
	if cfg.LLMURL != "" {
		model := llm.NewClient(cfg.LLMURL, cfg.LLMModel, cfg.LLMTimeout)
		cards := card.NewGenerator(model, card.VetAppointment)
		worker.EnableCards(cards)
		worker.SetCardsAtOnce(cfg.CardsAtOnce)
		worker.EnableTemplates(db, cards)
		worker.EnableDrugs(loadDrugs(cfg.DrugLists))
		layout = cards
		if cfg.ReviewEnabled {
			worker.EnableReviews(db, review.NewGenerator(model, cfg.LLMModel, cfg.ReviewMaxPromptTokens))
			worker.SetReviewWaitMax(cfg.ReviewWaitMax)
		}
		healthHandler.LLMOK = model.Healthy
	} else {
		slog.Warn("LLM_URL is empty, appointment cards are disabled")
	}
	if err := worker.Start(ctx); err != nil {
		return fmt.Errorf("start worker: %w", err)
	}

	var box *secretbox.Box
	if len(cfg.IntegrationsKey) > 0 {
		box, err = secretbox.New(cfg.IntegrationsKey)
		if err != nil {
			return fmt.Errorf("setup INTEGRATIONS_KEY: %w", err)
		}
	} else {
		slog.Warn("INTEGRATIONS_KEY is empty, the VetManager integration is disabled")
	}
	vmRegistry := vetmanager.NewRegistry(db, box)
	patientsService := patients.NewService(db, vmRegistry)
	patientsHandler := patients.NewHandler(patientsService, db)
	worker.EnablePatients(patientsService)

	appointmentsHandler := appointments.NewHandler(db, recordings, worker)
	appointmentsHandler.Patients = patientsService
	appointmentsHandler.Layout = layout
	appointmentsHandler.MaxUpload = cfg.MaxUploadBytes
	appointmentsHandler.UploadTimeout = cfg.UploadTimeout
	appointmentsHandler.PartSize = cfg.UploadPartSize
	appointmentsHandler.PartURLTTL = cfg.UploadPartURLTTL
	appointmentsHandler.AudioURLTTL = cfg.AudioURLTTL
	appointmentsHandler.ReviewModel = cfg.LLMModel
	if len(cfg.ReviewClinics) > 0 {
		appointmentsHandler.ReviewClinics = map[string]bool{}
		for _, id := range cfg.ReviewClinics {
			appointmentsHandler.ReviewClinics[id] = true
		}
	}

	// The dashboard and the alerts want to know at once when the GPU server
	// is gone, without the grace /health gives a busy ASR.
	watchHealth := func(ctx context.Context) health.Status {
		st := healthHandler.Check(ctx)
		if asr.Reachable(ctx) {
			st.ASR = "ok"
		} else {
			st.ASR = "unavailable"
		}
		return st
	}
	var notify alerts.Notifier
	switch {
	case cfg.TelegramBotToken != "" && len(cfg.TelegramChatIDs) > 0:
		tg := alerts.NewTelegram(cfg.TelegramBotToken, cfg.TelegramChatIDs)
		tg.BaseURL = cfg.TelegramAPIURL
		notify = tg
	case cfg.TelegramBotToken != "" || len(cfg.TelegramChatIDs) > 0:
		slog.Warn("TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_IDS go together; with one missing, alerts only show on the admin dashboard")
	default:
		slog.Warn("TELEGRAM_BOT_TOKEN is empty, alerts only show on the admin dashboard")
	}
	monitor := alerts.NewMonitor(db, watchHealth, notify)
	background.Add(1)
	go func() { defer background.Done(); monitor.Run(ctx) }()

	adminHandler := admin.NewHandler(cfg.AdminToken, !cfg.AdminInsecureCookie, db)
	if adminHandler != nil {
		adminHandler.Health = watchHealth
		adminHandler.GPUProgress = asr.Progress
		adminHandler.Alerts = monitor.Events
		adminHandler.Loads = db
		if cfg.LLMURL != "" {
			sampler := gpustats.New(cfg.LLMURL, cfg.GPUStatsURL)
			background.Add(1)
			go func() { defer background.Done(); sampler.Run(ctx) }()
			adminHandler.GPU = sampler.Samples
		}
	} else {
		slog.Warn("ADMIN_TOKEN is empty, the admin dashboard is off")
	}

	router := server.NewRouter(healthHandler, authService, appointmentsHandler, patientsHandler, settings.NewHandler(db).WithVetManager(settings.VetManager{
		Box: box, Resolver: vmRegistry.Resolver(), AllowedSuffixes: vetmanager.NewResolver().AllowedSuffixes, Forget: vmRegistry.Forget,
	}), adminHandler)
	srv := server.New(cfg, router)

	// Order matters: stop taking requests, then stop the worker and the
	// sweepers, and only then (deferred) close the database pool.
	err = srv.Run(ctx)
	stop()
	worker.Wait()
	background.Wait()
	if err != nil {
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

// loadDrugs reads the clinics' drug lists. A list that cannot be read is left
// out: cards are made as before.
func loadDrugs(paths map[string]string) map[string]*card.Drugs {
	lists := map[string]*card.Drugs{}
	for clinic, path := range paths {
		d, err := card.LoadDrugs(path)
		if err != nil {
			slog.Error("drug list left out", "clinic", clinic, "error", err)
			continue
		}
		lists[clinic] = d
		slog.Info("drug list loaded", "clinic", clinic, "names", d.Len())
	}
	return lists
}
