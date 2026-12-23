package config

import (
	"os"
	"strings"
	"testing"
)

func TestLoad_Success(t *testing.T) {
	// Save original env vars
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
	}()

	// Set test values
	os.Setenv("SUPABASE_URL", "https://test.supabase.co")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "test-service-role-key")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	if cfg.SupabaseURL != "https://test.supabase.co" {
		t.Errorf("SupabaseURL = %q, want %q", cfg.SupabaseURL, "https://test.supabase.co")
	}

	if cfg.SupabaseKey != "test-service-role-key" {
		t.Errorf("SupabaseKey = %q, want %q", cfg.SupabaseKey, "test-service-role-key")
	}
}

func TestLoad_DefaultValues(t *testing.T) {
	// Save original env vars
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
	}()

	os.Setenv("SUPABASE_URL", "https://test.supabase.co")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "test-key")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.MaxConcurrent != 5 {
		t.Errorf("MaxConcurrent = %d, want 5", cfg.MaxConcurrent)
	}

	if cfg.ArticleRetentionDays != 7 {
		t.Errorf("ArticleRetentionDays = %d, want 7", cfg.ArticleRetentionDays)
	}

	if cfg.HostRateLimitRPS != 2.0 {
		t.Errorf("HostRateLimitRPS = %v, want 2.0", cfg.HostRateLimitRPS)
	}

	if cfg.HostRateLimitBurst != 5 {
		t.Errorf("HostRateLimitBurst = %d, want 5", cfg.HostRateLimitBurst)
	}

	if cfg.CircuitFailureThreshold != 5 {
		t.Errorf("CircuitFailureThreshold = %d, want 5", cfg.CircuitFailureThreshold)
	}
	if cfg.CircuitBaseBackoffHours != 1 {
		t.Errorf("CircuitBaseBackoffHours = %d, want 1", cfg.CircuitBaseBackoffHours)
	}
	if cfg.CircuitMaxBackoffHours != 24 {
		t.Errorf("CircuitMaxBackoffHours = %d, want 24", cfg.CircuitMaxBackoffHours)
	}
}

func TestLoad_CircuitBreakerOverride(t *testing.T) {
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	origT := os.Getenv("CIRCUIT_FAILURE_THRESHOLD")
	origB := os.Getenv("CIRCUIT_BASE_BACKOFF_HOURS")
	origM := os.Getenv("CIRCUIT_MAX_BACKOFF_HOURS")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
		os.Setenv("CIRCUIT_FAILURE_THRESHOLD", origT)
		os.Setenv("CIRCUIT_BASE_BACKOFF_HOURS", origB)
		os.Setenv("CIRCUIT_MAX_BACKOFF_HOURS", origM)
	}()

	os.Setenv("SUPABASE_URL", "https://test.supabase.co")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "test-key")
	os.Setenv("CIRCUIT_FAILURE_THRESHOLD", "3")
	os.Setenv("CIRCUIT_BASE_BACKOFF_HOURS", "2")
	os.Setenv("CIRCUIT_MAX_BACKOFF_HOURS", "48")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.CircuitFailureThreshold != 3 {
		t.Errorf("CircuitFailureThreshold = %d, want 3", cfg.CircuitFailureThreshold)
	}
	if cfg.CircuitBaseBackoffHours != 2 {
		t.Errorf("CircuitBaseBackoffHours = %d, want 2", cfg.CircuitBaseBackoffHours)
	}
	if cfg.CircuitMaxBackoffHours != 48 {
		t.Errorf("CircuitMaxBackoffHours = %d, want 48", cfg.CircuitMaxBackoffHours)
	}
}

func TestLoad_HostRateLimitOverride(t *testing.T) {
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	origRPS := os.Getenv("HOST_RATE_LIMIT_RPS")
	origBurst := os.Getenv("HOST_RATE_LIMIT_BURST")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
		os.Setenv("HOST_RATE_LIMIT_RPS", origRPS)
		os.Setenv("HOST_RATE_LIMIT_BURST", origBurst)
	}()

	os.Setenv("SUPABASE_URL", "https://test.supabase.co")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "test-key")
	os.Setenv("HOST_RATE_LIMIT_RPS", "0.5")
	os.Setenv("HOST_RATE_LIMIT_BURST", "10")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.HostRateLimitRPS != 0.5 {
		t.Errorf("HostRateLimitRPS = %v, want 0.5", cfg.HostRateLimitRPS)
	}
	if cfg.HostRateLimitBurst != 10 {
		t.Errorf("HostRateLimitBurst = %d, want 10", cfg.HostRateLimitBurst)
	}
}

func TestLoad_HostRateLimitInvalidFailsFast(t *testing.T) {
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	origRPS := os.Getenv("HOST_RATE_LIMIT_RPS")
	origBurst := os.Getenv("HOST_RATE_LIMIT_BURST")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
		os.Setenv("HOST_RATE_LIMIT_RPS", origRPS)
		os.Setenv("HOST_RATE_LIMIT_BURST", origBurst)
	}()

	os.Setenv("SUPABASE_URL", "https://test.supabase.co")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "test-key")
	os.Setenv("HOST_RATE_LIMIT_RPS", "not-a-number")
	os.Setenv("HOST_RATE_LIMIT_BURST", "also-bad")

	cfg, err := Load()
	if err == nil {
		t.Fatalf("Load() error = nil, want fail-fast on invalid env values (got cfg %+v)", cfg)
	}
	if !strings.Contains(err.Error(), "HOST_RATE_LIMIT_RPS") {
		t.Errorf("error should name HOST_RATE_LIMIT_RPS: %v", err)
	}
	if !strings.Contains(err.Error(), "HOST_RATE_LIMIT_BURST") {
		t.Errorf("error should name HOST_RATE_LIMIT_BURST: %v", err)
	}
}

func TestLoad_MissingSupabaseURL(t *testing.T) {
	// Save original env vars
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
	}()

	os.Unsetenv("SUPABASE_URL")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "test-key")

	cfg, err := Load()
	if err == nil {
		t.Error("Load() should return error when SUPABASE_URL is missing")
	}

	if cfg != nil {
		t.Error("Load() should return nil config when error occurs")
	}
}

func TestLoad_MissingSupabaseKey(t *testing.T) {
	// Save original env vars
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
	}()

	os.Setenv("SUPABASE_URL", "https://test.supabase.co")
	os.Unsetenv("SUPABASE_SERVICE_ROLE_KEY")

	cfg, err := Load()
	if err == nil {
		t.Error("Load() should return error when SUPABASE_SERVICE_ROLE_KEY is missing")
	}

	if cfg != nil {
		t.Error("Load() should return nil config when error occurs")
	}
}

func TestLoad_BothMissing(t *testing.T) {
	// Save original env vars
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
	}()

	os.Unsetenv("SUPABASE_URL")
	os.Unsetenv("SUPABASE_SERVICE_ROLE_KEY")

	cfg, err := Load()
	if err == nil {
		t.Error("Load() should return error when both env vars are missing")
	}

	if cfg != nil {
		t.Error("Load() should return nil config when error occurs")
	}
}

func TestLoad_EmptySupabaseURL(t *testing.T) {
	// Save original env vars
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
	}()

	os.Setenv("SUPABASE_URL", "")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "test-key")

	cfg, err := Load()
	if err == nil {
		t.Error("Load() should return error when SUPABASE_URL is empty string")
	}

	if cfg != nil {
		t.Error("Load() should return nil config when error occurs")
	}
}

func TestLoad_EmptySupabaseKey(t *testing.T) {
	// Save original env vars
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
	}()

	os.Setenv("SUPABASE_URL", "https://test.supabase.co")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "")

	cfg, err := Load()
	if err == nil {
		t.Error("Load() should return error when SUPABASE_SERVICE_ROLE_KEY is empty string")
	}

	if cfg != nil {
		t.Error("Load() should return nil config when error occurs")
	}
}

func TestLoad_RejectsNonHTTPSUrl(t *testing.T) {
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
	}()
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "k")

	// Plain HTTP non-loopback host must be rejected to prevent cleartext
	// leak of the service-role key on a misconfig.
	os.Setenv("SUPABASE_URL", "http://attacker.example.com")
	if _, err := Load(); err == nil {
		t.Error("Load() should reject http:// non-loopback URL")
	}
}

func TestLoad_AllowsLoopbackHTTP(t *testing.T) {
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
	}()
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "k")

	for _, u := range []string{
		"http://localhost:54321",
		"http://localhost/",
		"http://127.0.0.1:8000",
		"http://127.0.0.1/",
		"http://[::1]:8000",
		"http://[::1]/",
	} {
		os.Setenv("SUPABASE_URL", u)
		if _, err := Load(); err != nil {
			t.Errorf("Load() rejected loopback http %q: %v", u, err)
		}
	}
}

func TestLoad_PruneDaysDefaults(t *testing.T) {
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	origImg := os.Getenv("IMAGE_PRUNE_DAYS")
	origCnt := os.Getenv("CONTENT_PRUNE_DAYS")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
		os.Setenv("IMAGE_PRUNE_DAYS", origImg)
		os.Setenv("CONTENT_PRUNE_DAYS", origCnt)
	}()

	os.Setenv("SUPABASE_URL", "https://test.supabase.co")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "test-key")
	os.Unsetenv("IMAGE_PRUNE_DAYS")
	os.Unsetenv("CONTENT_PRUNE_DAYS")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ImagePruneDays != 3 {
		t.Errorf("ImagePruneDays = %d, want 3", cfg.ImagePruneDays)
	}
	if cfg.ContentPruneDays != 2 {
		t.Errorf("ContentPruneDays = %d, want 2", cfg.ContentPruneDays)
	}
}

func TestLoad_PruneDaysOverride(t *testing.T) {
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	origImg := os.Getenv("IMAGE_PRUNE_DAYS")
	origCnt := os.Getenv("CONTENT_PRUNE_DAYS")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
		os.Setenv("IMAGE_PRUNE_DAYS", origImg)
		os.Setenv("CONTENT_PRUNE_DAYS", origCnt)
	}()

	os.Setenv("SUPABASE_URL", "https://test.supabase.co")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "test-key")
	os.Setenv("IMAGE_PRUNE_DAYS", "5")
	os.Setenv("CONTENT_PRUNE_DAYS", "4")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ImagePruneDays != 5 {
		t.Errorf("ImagePruneDays = %d, want 5", cfg.ImagePruneDays)
	}
	if cfg.ContentPruneDays != 4 {
		t.Errorf("ContentPruneDays = %d, want 4", cfg.ContentPruneDays)
	}
}

func TestLoad_PruneDaysInvalidStringFailsFast(t *testing.T) {
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	origImg := os.Getenv("IMAGE_PRUNE_DAYS")
	origCnt := os.Getenv("CONTENT_PRUNE_DAYS")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
		os.Setenv("IMAGE_PRUNE_DAYS", origImg)
		os.Setenv("CONTENT_PRUNE_DAYS", origCnt)
	}()

	os.Setenv("SUPABASE_URL", "https://test.supabase.co")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "test-key")
	os.Setenv("IMAGE_PRUNE_DAYS", "not-a-number")
	os.Setenv("CONTENT_PRUNE_DAYS", "also-bad")

	cfg, err := Load()
	if err == nil {
		t.Fatalf("Load() error = nil, want fail-fast on invalid env values (got cfg %+v)", cfg)
	}
	if !strings.Contains(err.Error(), "IMAGE_PRUNE_DAYS") || !strings.Contains(err.Error(), "CONTENT_PRUNE_DAYS") {
		t.Errorf("error should name both invalid vars: %v", err)
	}
}

func TestLoad_ImagePruneDaysOutOfBounds(t *testing.T) {
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	origImg := os.Getenv("IMAGE_PRUNE_DAYS")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
		os.Setenv("IMAGE_PRUNE_DAYS", origImg)
	}()

	os.Setenv("SUPABASE_URL", "https://test.supabase.co")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "test-key")

	for _, badValue := range []string{"-1", "0", "8", "365"} {
		os.Setenv("IMAGE_PRUNE_DAYS", badValue)
		cfg, err := Load()
		if err == nil {
			t.Errorf("Load() with IMAGE_PRUNE_DAYS=%q should error, got nil", badValue)
		}
		if cfg != nil {
			t.Errorf("Load() with IMAGE_PRUNE_DAYS=%q should return nil cfg on error", badValue)
		}
	}
}

func TestLoad_ContentPruneDaysOutOfBounds(t *testing.T) {
	origURL := os.Getenv("SUPABASE_URL")
	origKey := os.Getenv("SUPABASE_SERVICE_ROLE_KEY")
	origImg := os.Getenv("IMAGE_PRUNE_DAYS")
	origCnt := os.Getenv("CONTENT_PRUNE_DAYS")
	defer func() {
		os.Setenv("SUPABASE_URL", origURL)
		os.Setenv("SUPABASE_SERVICE_ROLE_KEY", origKey)
		os.Setenv("IMAGE_PRUNE_DAYS", origImg)
		os.Setenv("CONTENT_PRUNE_DAYS", origCnt)
	}()

	os.Setenv("SUPABASE_URL", "https://test.supabase.co")
	os.Setenv("SUPABASE_SERVICE_ROLE_KEY", "test-key")
	// Keep IMAGE valid so we reach the CONTENT check (covers the second
	// validatePruneDays branch in Load).
	os.Setenv("IMAGE_PRUNE_DAYS", "3")

	for _, badValue := range []string{"-1", "0", "8"} {
		os.Setenv("CONTENT_PRUNE_DAYS", badValue)
		cfg, err := Load()
		if err == nil {
			t.Errorf("Load() with CONTENT_PRUNE_DAYS=%q should error, got nil", badValue)
		}
		if cfg != nil {
			t.Errorf("Load() with CONTENT_PRUNE_DAYS=%q should return nil cfg on error", badValue)
		}
	}
}

func TestIsLoopbackHTTP(t *testing.T) {
	allowed := []string{
		"http://localhost:8000",
		"http://localhost/",
		"http://127.0.0.1:9999",
		"http://127.0.0.1/path",
		"http://[::1]:1",
		"http://[::1]/",
	}
	for _, u := range allowed {
		if !isLoopbackHTTP(u) {
			t.Errorf("isLoopbackHTTP(%q) = false, want true", u)
		}
	}

	rejected := []string{
		"http://attacker.com",
		"http://example.com:8080",
		"https://localhost",
		"http://localhost.evil.com",
		"http://127.0.0.1.evil.com",
		"",
	}
	for _, u := range rejected {
		if isLoopbackHTTP(u) {
			t.Errorf("isLoopbackHTTP(%q) = true, want false", u)
		}
	}
}
