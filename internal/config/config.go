package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/postman17/gophprofile/internal/resilience"
)

const (
	DefaultHTTPAddr    = ":8080"
	DefaultMaxFileSize = 10 * 1024 * 1024
	DefaultS3Bucket    = "avatars"

	DefaultKafkaTopicUploaded  = "avatar.uploaded"
	DefaultKafkaTopicDeleted   = "avatar.delete"
	DefaultKafkaTopicDLQ       = "avatar.dlq"
	DefaultKafkaConsumerGroup  = "avatar-worker"
	DefaultWorkerRetries       = 3
	DefaultWorkerBaseDelay     = time.Second
	DefaultGracefulTimeout     = 15 * time.Second
	DefaultShutdownWaitTimeout = 10 * time.Second
)

type Config struct {
	RateLimitRPS          float64
	RateLimitBurst        int
	Resilience            resilience.Options
	KafkaAutoCreateTopics bool
	MigrateOnStart        bool
	MetricsAddr           string
	HTTPAddr              string
	DatabaseURL           string
	MaxFileSize           int64

	KafkaBrokers       []string
	KafkaTopicUploaded string
	KafkaTopicDeleted  string
	KafkaTopicDLQ      string
	KafkaConsumerGroup string

	S3Endpoint  string
	S3AccessKey string
	S3SecretKey string
	S3Bucket    string

	WorkerRetries   int
	WorkerBaseDelay time.Duration
}

func Load() (Config, error) {
	rateRPS, err := strconv.ParseFloat(getenv("RATE_LIMIT_RPS", "50"), 64)
	if err != nil || math.IsNaN(rateRPS) || math.IsInf(rateRPS, 0) || rateRPS < 0 {
		return Config{}, errors.New("config: RATE_LIMIT_RPS must be a finite non-negative number")
	}
	rateBurst, err := getenvInt64("RATE_LIMIT_BURST", 100)
	if err != nil {
		return Config{}, err
	}
	if rateBurst < 1 || rateBurst > 1000000 {
		return Config{}, errors.New("config: RATE_LIMIT_BURST must be between 1 and 1000000")
	}
	failures, err := strconv.ParseUint(getenv("CIRCUIT_BREAKER_FAILURES", "5"), 10, 32)
	if err != nil {
		return Config{}, fmt.Errorf("config: CIRCUIT_BREAKER_FAILURES: %w", err)
	}
	if failures < 1 || failures > 1000000 {
		return Config{}, errors.New("config: CIRCUIT_BREAKER_FAILURES must be between 1 and 1000000")
	}
	openTimeout, err := getenvDuration("CIRCUIT_BREAKER_OPEN_TIMEOUT", 30*time.Second)
	if err != nil {
		return Config{}, err
	}
	dependencyTimeout, err := getenvDuration("DEPENDENCY_TIMEOUT", 10*time.Second)
	if err != nil {
		return Config{}, err
	}
	if openTimeout <= 0 || dependencyTimeout <= 0 {
		return Config{}, errors.New("config: CIRCUIT_BREAKER_OPEN_TIMEOUT and DEPENDENCY_TIMEOUT must be positive")
	}
	migrateOnStart, err := getenvBool("MIGRATE_ON_START", true)
	if err != nil {
		return Config{}, err
	}
	kafkaAutoCreateTopics, err := getenvBool("KAFKA_AUTO_CREATE_TOPICS", true)
	if err != nil {
		return Config{}, err
	}
	maxFileSize, err := getenvInt64("MAX_FILE_SIZE", DefaultMaxFileSize)
	if err != nil {
		return Config{}, err
	}
	workerRetries, err := getenvInt64("WORKER_RETRIES", DefaultWorkerRetries)
	if err != nil {
		return Config{}, err
	}
	workerBaseDelay, err := getenvDuration("WORKER_BASE_DELAY", DefaultWorkerBaseDelay)
	if err != nil {
		return Config{}, err
	}

	cfg := Config{
		RateLimitRPS:          rateRPS,
		RateLimitBurst:        int(rateBurst),
		Resilience:            resilience.Options{Failures: failures, OpenTimeout: openTimeout, CallTimeout: dependencyTimeout},
		MigrateOnStart:        migrateOnStart,
		KafkaAutoCreateTopics: kafkaAutoCreateTopics,
		MetricsAddr:           getenv("METRICS_ADDR", ":9090"),
		HTTPAddr:              getenv("HTTP_ADDR", DefaultHTTPAddr),
		DatabaseURL:           getenv("DATABASE_URL", ""),
		MaxFileSize:           maxFileSize,

		KafkaBrokers:       getenvList("KAFKA_BROKERS", nil),
		KafkaTopicUploaded: getenv("KAFKA_TOPIC_UPLOADED", DefaultKafkaTopicUploaded),
		KafkaTopicDeleted:  getenv("KAFKA_TOPIC_DELETED", DefaultKafkaTopicDeleted),
		KafkaTopicDLQ:      getenv("KAFKA_TOPIC_DLQ", DefaultKafkaTopicDLQ),
		KafkaConsumerGroup: getenv("KAFKA_CONSUMER_GROUP", DefaultKafkaConsumerGroup),

		S3Endpoint:  getenv("S3_ENDPOINT", ""),
		S3AccessKey: getenv("S3_ACCESS_KEY", ""),
		S3SecretKey: getenv("S3_SECRET_KEY", ""),
		S3Bucket:    getenv("S3_BUCKET", DefaultS3Bucket),

		WorkerRetries:   int(workerRetries),
		WorkerBaseDelay: workerBaseDelay,
	}

	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) validate() error {
	if c.DatabaseURL == "" {
		return errors.New("config: DATABASE_URL is required")
	}
	if len(c.KafkaBrokers) == 0 {
		return errors.New("config: KAFKA_BROKERS is required")
	}
	if c.S3Endpoint == "" {
		return errors.New("config: S3_ENDPOINT is required")
	}
	if c.S3AccessKey == "" || c.S3SecretKey == "" {
		return errors.New("config: S3_ACCESS_KEY and S3_SECRET_KEY are required")
	}
	if c.S3Bucket == "" {
		return errors.New("config: S3_BUCKET is required")
	}
	if c.MaxFileSize <= 0 {
		return fmt.Errorf("config: MAX_FILE_SIZE must be positive, got %d", c.MaxFileSize)
	}
	if c.WorkerRetries <= 0 {
		return fmt.Errorf("config: WORKER_RETRIES must be positive, got %d", c.WorkerRetries)
	}
	if c.WorkerBaseDelay <= 0 {
		return fmt.Errorf("config: WORKER_BASE_DELAY must be positive, got %s", c.WorkerBaseDelay)
	}
	return nil
}

func getenv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func getenvInt64(key string, def int64) (int64, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("config: parse %s=%q as integer: %w", key, v, err)
	}
	return n, nil
}

func getenvDuration(key string, def time.Duration) (time.Duration, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		return 0, fmt.Errorf("config: parse %s=%q as duration: %w", key, v, err)
	}
	return d, nil
}

func getenvList(key string, def []string) []string {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func getenvBool(key string, def bool) (bool, error) {
	value := getenv(key, strconv.FormatBool(def))
	result, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("config: parse %s=%q as boolean: %w", key, value, err)
	}
	return result, nil
}
