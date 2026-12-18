package internal

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

// maxKeysPerChannel is how many keys a channel keeps. Creating a key beyond
// this removes the oldest, so the previous key keeps working during a handover.
const maxKeysPerChannel = 2

// Generates a cryptographically secure random base64 string of the given length
func GenerateAPIKeyBase64(length int) (string, error) {
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("failed to generate API key: %w", err)
	}
	return base64.URLEncoding.WithPadding(base64.NoPadding).EncodeToString(bytes), nil
}

// keyTTL is how long a key lasts. It is read from the config on every check,
// so changing key_ttl_days applies to existing keys too.
func (a *App) keyTTL() time.Duration {
	return time.Duration(a.config.KeyTTLDays) * 24 * time.Hour
}

// keyExpiry parses a stored created_at value and returns when that key expires.
func (a *App) keyExpiry(createdAt string) (time.Time, error) {
	created, err := time.Parse(time.RFC3339, createdAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to parse created_at %q: %w", createdAt, err)
	}
	return created.Add(a.keyTTL()), nil
}

// Creates a new membership key for the given channel, keeping at most
// maxKeysPerChannel keys. Expiration is the creation time + the configured TTL.
func (a *App) CreateMembershipKey(ctx context.Context, channel string) (newKey string, expiration time.Time, err error) {
	newKey, err = GenerateAPIKeyBase64(32)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to generate API key: %w", err)
	}
	createdAt := time.Now().UTC()

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	// Load the existing keys, oldest first. Sort on the parsed time rather than
	// the stored string so keys written with different UTC offsets still order correctly.
	type storedKey struct {
		key     string
		created time.Time
	}
	rows, err := tx.QueryContext(ctx, "SELECT key, created_at FROM membership_keys WHERE channel = ? ORDER BY rowid", channel)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to query existing keys: %w", err)
	}
	var keys []storedKey
	for rows.Next() {
		var k, c string
		if err := rows.Scan(&k, &c); err != nil {
			rows.Close()
			return "", time.Time{}, fmt.Errorf("failed to scan key: %w", err)
		}
		created, err := time.Parse(time.RFC3339, c)
		if err != nil {
			created = time.Time{} // unreadable timestamps sort first, so they are pruned first
		}
		keys = append(keys, storedKey{key: k, created: created})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to read existing keys: %w", err)
	}
	slices.SortStableFunc(keys, func(x, y storedKey) int { return x.created.Compare(y.created) })

	// Remove the oldest keys so that, with the new one, the channel has maxKeysPerChannel.
	if extra := len(keys) - (maxKeysPerChannel - 1); extra > 0 {
		args := make([]any, extra)
		for i := range args {
			args[i] = keys[i].key
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", extra), ",")
		if _, err := tx.ExecContext(ctx, "DELETE FROM membership_keys WHERE key IN ("+placeholders+")", args...); err != nil {
			return "", time.Time{}, fmt.Errorf("failed to delete old keys: %w", err)
		}
	}

	_, err = tx.ExecContext(ctx, "INSERT INTO membership_keys (key, channel, created_at) VALUES (?, ?, ?)",
		newKey, channel, createdAt.Format(time.RFC3339Nano))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to insert new key: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return newKey, createdAt.Add(a.keyTTL()), nil
}

// Retrieves the unexpired keys for a channel and their expiration.
//
//	keys = GetMembershipKeys("channel")
//	keys["key"] -> expiration
func (a *App) GetMembershipKeys(ctx context.Context, channel string) (keyToExpiration map[string]time.Time, err error) {
	all, err := a.activeKeys(ctx, "SELECT channel, key, created_at FROM membership_keys WHERE channel = ?", channel)
	if err != nil {
		return nil, err
	}
	if keys, ok := all[channel]; ok {
		return keys, nil
	}
	return map[string]time.Time{}, nil
}

// Retrieves the unexpired keys for all channels and their expiration.
//
//	keys = GetAllMembershipKeys()
//	keys["channel"]["key"] -> expiration
func (a *App) GetAllMembershipKeys(ctx context.Context) (channelAndKeyToExpiration map[string]map[string]time.Time, err error) {
	return a.activeKeys(ctx, "SELECT channel, key, created_at FROM membership_keys")
}

// activeKeys runs a query returning (channel, key, created_at) rows and keeps the unexpired keys.
func (a *App) activeKeys(ctx context.Context, query string, args ...any) (map[string]map[string]time.Time, error) {
	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query keys: %w", err)
	}
	defer rows.Close()

	now := time.Now()
	results := make(map[string]map[string]time.Time)
	for rows.Next() {
		var channel, key, createdStr string
		if err := rows.Scan(&channel, &key, &createdStr); err != nil {
			return nil, fmt.Errorf("failed to scan key: %w", err)
		}
		expiration, err := a.keyExpiry(createdStr)
		if err != nil {
			slog.Error("skipping membership key with unreadable created_at", "channel", channel, "err", err)
			continue
		}
		if !now.Before(expiration) {
			continue // expired
		}
		if _, ok := results[channel]; !ok {
			results[channel] = make(map[string]time.Time)
		}
		results[channel][key] = expiration
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read keys: %w", err)
	}
	return results, nil
}

// Deletes all keys for the given channel
func (a *App) DeleteMembershipKeys(ctx context.Context, channel string) error {
	_, err := a.db.ExecContext(ctx, "DELETE FROM membership_keys WHERE channel = ?", channel)
	if err != nil {
		return fmt.Errorf("failed to delete keys: %w", err)
	}
	return nil
}

// deleteExpiredKeys removes every expired key and returns how many were removed.
func (a *App) deleteExpiredKeys(ctx context.Context) (int, error) {
	rows, err := a.db.QueryContext(ctx, "SELECT key, created_at FROM membership_keys")
	if err != nil {
		return 0, fmt.Errorf("failed to query keys: %w", err)
	}
	now := time.Now()
	var expired []any
	for rows.Next() {
		var key, createdStr string
		if err := rows.Scan(&key, &createdStr); err != nil {
			rows.Close()
			return 0, fmt.Errorf("failed to scan key: %w", err)
		}
		if expiration, err := a.keyExpiry(createdStr); err == nil && !now.Before(expiration) {
			expired = append(expired, key)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("failed to read keys: %w", err)
	}
	if len(expired) == 0 {
		return 0, nil
	}

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(expired)), ",")
	if _, err := a.db.ExecContext(ctx, "DELETE FROM membership_keys WHERE key IN ("+placeholders+")", expired...); err != nil {
		return 0, fmt.Errorf("failed to delete expired keys: %w", err)
	}
	return len(expired), nil
}

// Verifies a membership key and returns the channel it belongs to and when it
// expires. channel is empty if the key is unknown or expired. Expired keys are
// deleted as they are found.
func (a *App) VerifyMembershipKey(ctx context.Context, key string) (channel string, expiresAt time.Time, err error) {
	if key == "" {
		return "", time.Time{}, nil
	}

	var createdStr string
	err = a.db.QueryRowContext(ctx, "SELECT channel, created_at FROM membership_keys WHERE key = ?", key).Scan(&channel, &createdStr)
	if err == sql.ErrNoRows {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to query key: %w", err)
	}

	expiresAt, err = a.keyExpiry(createdStr)
	if err != nil {
		return "", time.Time{}, err
	}

	if !time.Now().Before(expiresAt) {
		if _, err := a.db.ExecContext(ctx, "DELETE FROM membership_keys WHERE key = ?", key); err != nil {
			slog.Warn("failed to delete expired membership key", "channel", channel, "err", err)
		}
		return "", time.Time{}, nil
	}

	return channel, expiresAt, nil
}

// Removes expired keys, then makes sure every configured channel has an active key.
func (a *App) EnsureMembershipKeys(ctx context.Context) error {
	if n, err := a.deleteExpiredKeys(ctx); err != nil {
		slog.Error("failed to delete expired membership keys", "err", err)
	} else if n > 0 {
		slog.Info("deleted expired membership keys", "count", n)
	}

	for _, channel := range a.config.Membership {
		keys, err := a.GetMembershipKeys(ctx, channel)
		if err != nil {
			slog.Error("failed to check membership keys on startup", "channel", channel, "err", err)
			continue // Non-fatal, try next
		}

		if len(keys) == 0 {
			if _, _, err := a.CreateMembershipKey(ctx, channel); err != nil {
				slog.Error("failed to create initial membership key", "channel", channel, "err", err)
				continue
			}
			slog.Info("Generated initial membership key", "channel", channel)
		}
	}
	return nil
}
