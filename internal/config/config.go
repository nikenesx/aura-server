package config

import (
	"encoding/base64"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultMaxUploadBytes int64 = 512 << 20
	defaultASRTimeout           = 30 * time.Minute
	defaultLLMTimeout           = 5 * time.Minute
	defaultReviewWait           = 10 * time.Minute
	defaultSessionTTL           = 30 * 24 * time.Hour
	defaultUploadTimeout        = 30 * time.Minute
	defaultPartSize       int64 = 16 << 20
	// S3 refuses multipart parts under 5 MiB (except the last one).
	minPartSize int64 = 5 << 20
)

type Config struct {
	HTTPAddr       string
	LogLevel       string
	ASRURL         string
	MaxUploadBytes int64
	ASRTimeout     time.Duration
	// UploadTimeout is how long one upload or audio download may run.
	UploadTimeout time.Duration
	// LLMURL is the OpenAI-compatible server for appointment cards; empty
	// disables cards.
	LLMURL string
	// GPUStatsURL (GPU_STATS_URL) is the GPU server's readings service
	// (deploy/gpu/stats) for the admin load page; empty leaves them out.
	GPUStatsURL string
	LLMModel    string
	LLMTimeout  time.Duration

	// DatabaseURL is the PostgreSQL connection string of the application role.
	// In production it is a unix socket: postgres:///aura?host=/var/run/postgresql&user=aura_app
	DatabaseURL string
	DBMaxConns  int32

	// Recordings live in S3. Prefix keeps environments apart in one bucket.
	S3Endpoint  string
	S3Region    string
	S3Bucket    string
	S3AccessKey string
	S3SecretKey string
	S3Prefix    string
	S3PathStyle bool

	// UploadPartSize is the size of one multipart piece the desktop app sends.
	UploadPartSize int64
	// UploadTTL is how long an unfinished upload may sit idle before it is aborted.
	UploadTTL time.Duration
	// Lifetimes of presigned URLs.
	UploadPartURLTTL time.Duration
	AudioURLTTL      time.Duration
	ASRAudioURLTTL   time.Duration
	// ASRWaitMax (ASR_WAIT_MAX) is how long a recording waits for an
	// unreachable ASR (the GPU server is off) before it fails. 0 = forever.
	ASRWaitMax time.Duration

	// DrugLists (DRUG_LISTS, comma-separated clinic-id=path) are clinics' drug
	// lists, one name per line: garbled names are put right before a card is
	// made.
	DrugLists map[string]string

	// ReviewEnabled (REVIEW_ENABLED, default true) turns on the card review button
	// when an LLM is configured. ReviewClinics (REVIEW_CLINICS, comma-separated
	// clinic ids) limits it to a pilot; empty means every clinic. ReviewWaitMax
	// (REVIEW_WAIT_MAX) is how long a review waits for an unavailable LLM before
	// it settles for the built-in checks. ReviewMaxPromptTokens
	// (REVIEW_MAX_PROMPT_TOKENS) is where the transcript is left out of a review's
	// prompt; 0 takes the default, which suits a 32k context.
	ReviewEnabled         bool
	ReviewClinics         []string
	ReviewWaitMax         time.Duration
	ReviewMaxPromptTokens int

	// CardsAtOnce (CARDS_AT_ONCE, 1 to 4, default 2) is how many cards are made
	// side by side; 1 goes back to one at a time.
	CardsAtOnce int

	SessionTTL time.Duration

	// IntegrationsKey (INTEGRATIONS_KEY, base64 of 32 bytes) encrypts the API
	// keys clinics give for outside systems such as VetManager. Empty disables
	// those integrations.
	IntegrationsKey []byte

	// AdminToken (ADMIN_TOKEN) opens the operator's dashboard at /admin;
	// empty: there is no dashboard. AdminInsecureCookie (ADMIN_INSECURE_COOKIE)
	// lets the cookie go over plain HTTP, for a local run only.
	AdminToken          string
	AdminInsecureCookie bool
	// TelegramBotToken and TelegramChatIDs (TELEGRAM_BOT_TOKEN,
	// TELEGRAM_CHAT_IDS, comma-separated) receive the alerts. Without both the
	// alerts only show on the dashboard: half of them is a warning, never a
	// reason for the API not to start.
	TelegramBotToken string
	TelegramChatIDs  []string
	// TelegramAPIURL (TELEGRAM_API_URL) is where the bot API is reached; a
	// relay when the hosting blocks api.telegram.org.
	TelegramAPIURL string
}

func Load() (Config, error) {
	cfg := Config{
		HTTPAddr:       envOrDefault("HTTP_ADDR", ":8080"),
		LogLevel:       envOrDefault("LOG_LEVEL", "info"),
		ASRURL:         strings.TrimRight(envOrDefault("ASR_URL", "http://127.0.0.1:8090"), "/"),
		MaxUploadBytes: defaultMaxUploadBytes,
		LLMURL:         strings.TrimRight(os.Getenv("LLM_URL"), "/"),
		GPUStatsURL:    strings.TrimSpace(os.Getenv("GPU_STATS_URL")),
		LLMModel:       envOrDefault("LLM_MODEL", "t-lite"),
		DatabaseURL:    os.Getenv("DATABASE_URL"),
		S3Endpoint:     strings.TrimRight(os.Getenv("S3_ENDPOINT"), "/"),
		S3Region:       envOrDefault("S3_REGION", "ru-1"),
		S3Bucket:       os.Getenv("S3_BUCKET"),
		S3AccessKey:    os.Getenv("S3_ACCESS_KEY"),
		S3SecretKey:    os.Getenv("S3_SECRET_KEY"),
		S3Prefix:       os.Getenv("S3_PREFIX"),
		S3PathStyle:    true,
		UploadPartSize: defaultPartSize,
		ReviewEnabled:  true,
		CardsAtOnce:    2,
	}
	cfg.AdminToken = strings.TrimSpace(os.Getenv("ADMIN_TOKEN"))
	if cfg.AdminToken != "" && len(cfg.AdminToken) < 24 {
		return Config{}, fmt.Errorf("ADMIN_TOKEN must be at least 24 characters (openssl rand -base64 32)")
	}
	if raw := os.Getenv("ADMIN_INSECURE_COOKIE"); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("ADMIN_INSECURE_COOKIE must be true or false")
		}
		cfg.AdminInsecureCookie = v
	}
	cfg.TelegramBotToken = strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	cfg.TelegramAPIURL = strings.TrimRight(envOrDefault("TELEGRAM_API_URL", "https://api.telegram.org"), "/")
	for _, id := range strings.Split(os.Getenv("TELEGRAM_CHAT_IDS"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			cfg.TelegramChatIDs = append(cfg.TelegramChatIDs, id)
		}
	}
	if raw := os.Getenv("REVIEW_ENABLED"); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("REVIEW_ENABLED must be true or false")
		}
		cfg.ReviewEnabled = v
	}
	for _, pair := range strings.Split(os.Getenv("DRUG_LISTS"), ",") {
		if pair = strings.TrimSpace(pair); pair == "" {
			continue
		}
		id, path, ok := strings.Cut(pair, "=")
		if !ok || strings.TrimSpace(id) == "" || strings.TrimSpace(path) == "" {
			return Config{}, fmt.Errorf("DRUG_LISTS must be clinic-id=path pairs")
		}
		if cfg.DrugLists == nil {
			cfg.DrugLists = map[string]string{}
		}
		cfg.DrugLists[strings.TrimSpace(id)] = strings.TrimSpace(path)
	}
	for _, id := range strings.Split(os.Getenv("REVIEW_CLINICS"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			cfg.ReviewClinics = append(cfg.ReviewClinics, id)
		}
	}
	if raw := os.Getenv("REVIEW_MAX_PROMPT_TOKENS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1000 {
			return Config{}, fmt.Errorf("REVIEW_MAX_PROMPT_TOKENS must be an integer of at least 1000")
		}
		cfg.ReviewMaxPromptTokens = n
	}
	if cfg.S3Prefix != "" && !strings.HasSuffix(cfg.S3Prefix, "/") {
		cfg.S3Prefix += "/"
	}
	if raw := os.Getenv("S3_PATH_STYLE"); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("S3_PATH_STYLE must be true or false")
		}
		cfg.S3PathStyle = v
	}
	for _, r := range []struct{ env, val string }{
		{"S3_ENDPOINT", cfg.S3Endpoint},
		{"S3_BUCKET", cfg.S3Bucket},
		{"S3_ACCESS_KEY", cfg.S3AccessKey},
		{"S3_SECRET_KEY", cfg.S3SecretKey},
	} {
		if r.val == "" {
			return Config{}, fmt.Errorf("%s must not be empty", r.env)
		}
	}

	if cfg.HTTPAddr == "" {
		return Config{}, fmt.Errorf("HTTP_ADDR must not be empty")
	}
	if cfg.ASRURL == "" {
		return Config{}, fmt.Errorf("ASR_URL must not be empty")
	}
	if cfg.DatabaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL must not be empty")
	}
	if raw := os.Getenv("DB_MAX_CONNS"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || n < 2 {
			return Config{}, fmt.Errorf("DB_MAX_CONNS must be an integer of at least 2")
		}
		cfg.DBMaxConns = int32(n)
	}

	if raw := os.Getenv("CARDS_AT_ONCE"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 4 {
			return Config{}, fmt.Errorf("CARDS_AT_ONCE must be an integer from 1 to 4")
		}
		cfg.CardsAtOnce = n
	}

	if raw := os.Getenv("INTEGRATIONS_KEY"); raw != "" {
		key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
		if err != nil || len(key) != 32 {
			return Config{}, fmt.Errorf("INTEGRATIONS_KEY must be base64 of exactly 32 bytes (openssl rand -base64 32)")
		}
		cfg.IntegrationsKey = key
	}

	if raw := os.Getenv("MAX_UPLOAD_BYTES"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("MAX_UPLOAD_BYTES must be a positive integer")
		}
		cfg.MaxUploadBytes = n
	}

	if raw := os.Getenv("UPLOAD_PART_SIZE"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < minPartSize {
			return Config{}, fmt.Errorf("UPLOAD_PART_SIZE must be an integer of at least %d", minPartSize)
		}
		cfg.UploadPartSize = n
	}

	durations := []struct {
		env string
		dst *time.Duration
		def time.Duration
	}{
		{"ASR_TIMEOUT", &cfg.ASRTimeout, defaultASRTimeout},
		{"LLM_TIMEOUT", &cfg.LLMTimeout, defaultLLMTimeout},
		{"SESSION_TTL", &cfg.SessionTTL, defaultSessionTTL},
		{"UPLOAD_TIMEOUT", &cfg.UploadTimeout, defaultUploadTimeout},
		{"UPLOAD_TTL", &cfg.UploadTTL, 24 * time.Hour},
		{"UPLOAD_PART_URL_TTL", &cfg.UploadPartURLTTL, time.Hour},
		{"AUDIO_URL_TTL", &cfg.AudioURLTTL, 15 * time.Minute},
		{"ASR_AUDIO_URL_TTL", &cfg.ASRAudioURLTTL, 2 * time.Hour},
		{"ASR_WAIT_MAX", &cfg.ASRWaitMax, 0},
		{"REVIEW_WAIT_MAX", &cfg.ReviewWaitMax, defaultReviewWait},
	}
	for _, d := range durations {
		*d.dst = d.def
		raw := os.Getenv(d.env)
		if raw == "" {
			continue
		}
		v, err := time.ParseDuration(raw)
		if err != nil || v <= 0 {
			return Config{}, fmt.Errorf("%s must be a positive duration", d.env)
		}
		*d.dst = v
	}

	return cfg, nil
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
