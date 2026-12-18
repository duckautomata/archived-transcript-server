package internal

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Retrieves the config from config.yaml
func GetConfig() (Config, error) {
	return LoadConfig("config.yaml")
}

// LoadConfig reads and validates the config at path.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("unable to read yaml file: %w", err)
	}

	var config Config
	if err := yaml.Unmarshal(data, &config); err != nil {
		return Config{}, fmt.Errorf("unable to unmarshal yaml: %w", err)
	}

	if err := config.Validate(); err != nil {
		return Config{}, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return config, nil
}

// Validate reports every problem with the config at once.
func (c Config) Validate() error {
	var errs []error
	if strings.TrimSpace(c.APIKey) == "" {
		errs = append(errs, errors.New("api_key must be set: it protects transcript uploads and membership key management"))
	}
	if len(c.Membership) > 0 && c.KeyTTLDays <= 0 {
		errs = append(errs, errors.New("key_ttl_days must be greater than 0 when membership channels are configured"))
	}
	if err := c.Database.validate(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Defaults used for any database setting left out of the config.
const (
	defaultJournalMode   = "WAL"
	defaultBusyTimeoutMS = 5000
	defaultSynchronous   = "NORMAL"
	defaultCacheSizeKB   = 64000    // 64MB per connection; also how much a sort may hold in memory before spilling
	defaultTempStore     = "FILE"   // see README: faster than MEMORY under concurrent searches, and bounded
	defaultMmapSizeBytes = 20 << 30 // map the whole file; SQLite only maps the file's actual size, up to 64GiB
	defaultMaxOpenConns  = 8

	// SQLite stores cache_size as a 32-bit int; larger values silently become 0.
	maxCacheSizeKB = 1 << 31
)

// withDefaults fills in any setting left at its zero value.
func (c DatabaseConfig) withDefaults() DatabaseConfig {
	if c.JournalMode == "" {
		c.JournalMode = defaultJournalMode
	}
	if c.BusyTimeoutMS == 0 {
		c.BusyTimeoutMS = defaultBusyTimeoutMS
	}
	if c.Synchronous == "" {
		c.Synchronous = defaultSynchronous
	}
	if c.CacheSizeKB == 0 {
		c.CacheSizeKB = defaultCacheSizeKB
	}
	if c.TempStore == "" {
		c.TempStore = defaultTempStore
	}
	if c.MmapSizeBytes == nil {
		mmap := int64(defaultMmapSizeBytes)
		c.MmapSizeBytes = &mmap
	}
	if c.MaxOpenConns == 0 {
		c.MaxOpenConns = defaultMaxOpenConns
	}
	return c
}

// validate checks the values that end up in PRAGMA statements, so a typo fails
// at startup instead of being silently ignored by SQLite.
func (c DatabaseConfig) validate() error {
	var errs []error
	check := func(name, value string, allowed ...string) {
		if value != "" && !slices.Contains(allowed, strings.ToUpper(value)) {
			errs = append(errs, fmt.Errorf("database.%s %q is not one of %s", name, value, strings.Join(allowed, ", ")))
		}
	}
	check("journal_mode", c.JournalMode, "DELETE", "TRUNCATE", "PERSIST", "MEMORY", "WAL", "OFF")
	check("synchronous", c.Synchronous, "OFF", "NORMAL", "FULL", "EXTRA", "0", "1", "2", "3")
	check("temp_store", c.TempStore, "DEFAULT", "FILE", "MEMORY", "0", "1", "2")
	if c.BusyTimeoutMS < 0 {
		errs = append(errs, errors.New("database.busy_timeout_ms must not be negative"))
	}
	if c.CacheSizeKB < 0 {
		errs = append(errs, errors.New("database.cache_size_kb must not be negative"))
	}
	if c.CacheSizeKB > maxCacheSizeKB {
		errs = append(errs, fmt.Errorf("database.cache_size_kb is in KiB and must be at most %d", maxCacheSizeKB))
	}
	if c.MmapSizeBytes != nil && *c.MmapSizeBytes < 0 {
		errs = append(errs, errors.New("database.mmap_size_bytes must not be negative"))
	}
	if c.MaxOpenConns < 0 {
		errs = append(errs, errors.New("database.max_open_conns must not be negative"))
	}
	return errors.Join(errs...)
}

// pragmas returns the per-connection settings to apply to every new connection.
// Call it on a config that has been through withDefaults.
func (c DatabaseConfig) pragmas() []string {
	return []string{
		fmt.Sprintf("PRAGMA journal_mode=%s;", c.JournalMode),
		fmt.Sprintf("PRAGMA busy_timeout=%d;", c.BusyTimeoutMS),
		fmt.Sprintf("PRAGMA synchronous=%s;", c.Synchronous),
		"PRAGMA foreign_keys=ON;",
		fmt.Sprintf("PRAGMA cache_size=%d;", -c.CacheSizeKB), // negative means KiB
		fmt.Sprintf("PRAGMA temp_store=%s;", c.TempStore),
		fmt.Sprintf("PRAGMA mmap_size=%d;", *c.MmapSizeBytes),
	}
}
