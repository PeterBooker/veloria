package config

import (
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/go-playground/validator/v10"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setEnv(t *testing.T, key, value string) {
	t.Helper()
	t.Setenv(key, value)
}

func TestConfigDefaults(t *testing.T) {
	os.Clearenv()
	cfg, err := New()
	require.NoError(t, err)

	// Assert that default values are correctly set
	assert.Equal(t, "Veloria Core", cfg.Name)
	assert.Equal(t, 9071, cfg.Port)
	assert.Equal(t, "development", cfg.Env)
	assert.Equal(t, "/etc/veloria/data", cfg.DataDir)
	assert.Equal(t, int64(2500), cfg.HTTPTimeout)
	assert.Equal(t, 30*time.Second, cfg.HTTPHandlerTimeout)
	assert.Equal(t, 30*time.Second, cfg.HTTPReadTimeout)
	assert.Equal(t, 5*time.Second, cfg.HTTPReadHeaderTimeout)
	assert.Equal(t, 30*time.Second, cfg.HTTPWriteTimeout)
	assert.Equal(t, 60*time.Second, cfg.HTTPIdleTimeout)
	assert.Equal(t, 10*time.Second, cfg.HTTPShutdownTimeout)
	assert.Equal(t, true, cfg.HTTPRateLimitEnabled)
	assert.Equal(t, "localhost", cfg.DBHost)
	assert.Equal(t, 5432, cfg.DBPort)
	assert.Equal(t, "veloria", cfg.DBName)
	assert.Equal(t, "root", cfg.DBUser)
	assert.Equal(t, "", cfg.DBPass)
	assert.Equal(t, "disable", cfg.DBSSLMode)
	assert.Equal(t, "UTC", cfg.DBTimeZone)
	assert.Equal(t, 5, cfg.DBConnectTimeout)
	assert.Equal(t, 3*time.Second, cfg.DBPingTimeout)
	assert.Equal(t, 10, cfg.DBMaxIdleConns)
	assert.Equal(t, 100, cfg.DBMaxOpenConns)
	assert.Equal(t, 10*time.Minute, cfg.DBConnMaxIdleTime)
	assert.Equal(t, time.Hour, cfg.DBConnMaxLifetime)
	assert.Equal(t, true, cfg.S3EnsureBucket)
	assert.Equal(t, 5*time.Second, cfg.S3InitTimeout)
	assert.Equal(t, "", cfg.OAuthBaseURL)
	assert.Equal(t, "", cfg.SessionSecret)
	assert.Equal(t, "", cfg.AspireCloudAPIKey)
	assert.Equal(t, "", cfg.CloudflareAPIToken)
	assert.Equal(t, 24, cfg.SearchConcurrency)
	assert.Equal(t, 90, cfg.SearchRetentionDays)
	assert.Empty(t, cfg.TrustedProxies)
}

func TestConfigWithEnv(t *testing.T) {
	setEnv(t, "APP_NAME", "fundy_blaze")
	setEnv(t, "PORT", "8080")
	setEnv(t, "ENV", "production")
	setEnv(t, "DATA_DIR", "/custom/data/dir")
	setEnv(t, "HTTP_TIMEOUT", "5000")
	setEnv(t, "HTTP_HANDLER_TIMEOUT", "12s")
	setEnv(t, "HTTP_READ_TIMEOUT", "11s")
	setEnv(t, "HTTP_READ_HEADER_TIMEOUT", "4s")
	setEnv(t, "HTTP_WRITE_TIMEOUT", "13s")
	setEnv(t, "HTTP_IDLE_TIMEOUT", "70s")
	setEnv(t, "HTTP_SHUTDOWN_TIMEOUT", "9s")
	setEnv(t, "HTTP_RATE_LIMIT_ENABLED", "false")
	setEnv(t, "DB_HOST", "customhost")
	setEnv(t, "DB_PORT", "5432")
	setEnv(t, "DB_DATABASE", "customdb")
	setEnv(t, "DB_USERNAME", "customuser")
	setEnv(t, "DB_PASSWORD", "custompass")
	setEnv(t, "DB_SSLMODE", "verify-full")
	setEnv(t, "DB_TIMEZONE", "Europe/London")
	setEnv(t, "DB_CONNECT_TIMEOUT", "7")
	setEnv(t, "DB_PING_TIMEOUT", "2s")
	setEnv(t, "DB_MAX_IDLE_CONNS", "3")
	setEnv(t, "DB_MAX_OPEN_CONNS", "9")
	setEnv(t, "DB_CONN_MAX_IDLE_TIME", "2m")
	setEnv(t, "DB_CONN_MAX_LIFETIME", "30m")
	setEnv(t, "S3_ENSURE_BUCKET", "true")
	setEnv(t, "S3_INIT_TIMEOUT", "8s")
	setEnv(t, "OAUTH_BASE_URL", "https://example.com")
	setEnv(t, "SESSION_SECRET", "super-secret")
	setEnv(t, "ASPIRE_CLOUD_API_KEY", "test-aspire-key")
	setEnv(t, "CLOUDFLARE_API_TOKEN", "test-cf-token")
	setEnv(t, "SEARCH_CONCURRENCY", "8")
	cfg, err := New()
	require.NoError(t, err)

	// Assert that environment variables override the defaults
	assert.Equal(t, "fundy_blaze", cfg.Name)
	assert.Equal(t, 8080, cfg.Port)
	assert.Equal(t, "production", cfg.Env)
	assert.Equal(t, "/custom/data/dir", cfg.DataDir)
	assert.Equal(t, int64(5000), cfg.HTTPTimeout)
	assert.Equal(t, 12*time.Second, cfg.HTTPHandlerTimeout)
	assert.Equal(t, 11*time.Second, cfg.HTTPReadTimeout)
	assert.Equal(t, 4*time.Second, cfg.HTTPReadHeaderTimeout)
	assert.Equal(t, 13*time.Second, cfg.HTTPWriteTimeout)
	assert.Equal(t, 70*time.Second, cfg.HTTPIdleTimeout)
	assert.Equal(t, 9*time.Second, cfg.HTTPShutdownTimeout)
	assert.Equal(t, false, cfg.HTTPRateLimitEnabled)
	assert.Equal(t, "customhost", cfg.DBHost)
	assert.Equal(t, 5432, cfg.DBPort)
	assert.Equal(t, "customdb", cfg.DBName)
	assert.Equal(t, "customuser", cfg.DBUser)
	assert.Equal(t, "custompass", cfg.DBPass)
	assert.Equal(t, "verify-full", cfg.DBSSLMode)
	assert.Equal(t, "Europe/London", cfg.DBTimeZone)
	assert.Equal(t, 7, cfg.DBConnectTimeout)
	assert.Equal(t, 2*time.Second, cfg.DBPingTimeout)
	assert.Equal(t, 3, cfg.DBMaxIdleConns)
	assert.Equal(t, 9, cfg.DBMaxOpenConns)
	assert.Equal(t, 2*time.Minute, cfg.DBConnMaxIdleTime)
	assert.Equal(t, 30*time.Minute, cfg.DBConnMaxLifetime)
	assert.Equal(t, true, cfg.S3EnsureBucket)
	assert.Equal(t, 8*time.Second, cfg.S3InitTimeout)
	assert.Equal(t, "https://example.com", cfg.OAuthBaseURL)
	assert.Equal(t, "super-secret", cfg.SessionSecret)
	assert.Equal(t, "test-aspire-key", cfg.AspireCloudAPIKey)
	assert.Equal(t, "test-cf-token", cfg.CloudflareAPIToken)
	assert.Equal(t, 8, cfg.SearchConcurrency)
}

func TestConfigValidation_InvalidPort(t *testing.T) {
	os.Clearenv()
	setEnv(t, "PORT", "0")
	_, err := New()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "Port")
}

func TestConfigValidation_PortTooHigh(t *testing.T) {
	os.Clearenv()
	setEnv(t, "PORT", "99999")
	_, err := New()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "Port")
}

func TestConfigValidation_InvalidDBPort(t *testing.T) {
	os.Clearenv()
	setEnv(t, "DB_PORT", "0")
	_, err := New()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "DBPort")
}

func TestConfigValidation_InvalidConcurrency(t *testing.T) {
	os.Clearenv()
	setEnv(t, "INDEXER_CONCURRENCY", "0")
	_, err := New()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "IndexerConcurrency")
}

func TestConfigValidation_InvalidSearchConcurrency(t *testing.T) {
	os.Clearenv()
	setEnv(t, "SEARCH_CONCURRENCY", "0")
	_, err := New()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "SearchConcurrency")
}

func TestConfigSearchRetentionDays(t *testing.T) {
	os.Clearenv()
	setEnv(t, "SEARCH_RETENTION_DAYS", "0")
	cfg, err := New()
	require.NoError(t, err)
	assert.Equal(t, 0, cfg.SearchRetentionDays)
}

func TestConfigValidation_NegativeSearchRetention(t *testing.T) {
	os.Clearenv()
	setEnv(t, "SEARCH_RETENTION_DAYS", "-1")
	_, err := New()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "SearchRetentionDays")
}

func TestConfigValidation_CloudflareTokenRequiredInProduction(t *testing.T) {
	os.Clearenv()
	setEnv(t, "ENV", "production")
	setEnv(t, "APP_URL", "https://example.com")
	// CLOUDFLARE_API_TOKEN not set
	_, err := New()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "CLOUDFLARE_API_TOKEN")
}

func TestConfigValidation_CloudflareTokenNotRequiredInDev(t *testing.T) {
	os.Clearenv()
	setEnv(t, "ENV", "development")
	setEnv(t, "APP_URL", "https://example.com")
	cfg, err := New()
	require.NoError(t, err)
	assert.Equal(t, "", cfg.CloudflareAPIToken)
}

func TestConfigValidation_CloudflareTokenNotRequiredWithoutAppURL(t *testing.T) {
	os.Clearenv()
	setEnv(t, "ENV", "production")
	// APP_URL not set — TLS won't be enabled
	cfg, err := New()
	require.NoError(t, err)
	assert.Equal(t, "", cfg.CloudflareAPIToken)
}

func TestConfigTrustedProxies(t *testing.T) {
	os.Clearenv()
	setEnv(t, "TRUSTED_PROXIES", "10.0.0.0/8, 192.168.1.7/24,2001:db8::/32,")
	cfg, err := New()
	require.NoError(t, err)
	assert.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("192.168.1.0/24"),
		netip.MustParsePrefix("2001:db8::/32"),
	}, cfg.TrustedProxies)
}

func TestConfigValidation_InvalidTrustedProxies(t *testing.T) {
	for _, value := range []string{"10.0.0.1", "10.0.0.0/33", "proxy.example.com", "10.0.0.0/8,nope"} {
		t.Run(value, func(t *testing.T) {
			os.Clearenv()
			setEnv(t, "TRUSTED_PROXIES", value)
			_, err := New()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "TRUSTED_PROXIES")
		})
	}
}

func TestConfigValidation_RequiredFields(t *testing.T) {
	v := validator.New()
	cfg := &Config{
		Port:               9071,
		DBPort:             5432,
		IndexerConcurrency: 1,
		SearchConcurrency:  4,
		// DBHost, DBName, DBUser, DataDir left empty — should fail required
	}
	err := v.Struct(cfg)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "DataDir")
	assert.Contains(t, err.Error(), "DBHost")
	assert.Contains(t, err.Error(), "DBName")
	assert.Contains(t, err.Error(), "DBUser")
}
