package im

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// ReplayGuard provides cross-replica idempotency and rate limiting backed by
// shared storage. Both operations must be atomic across replicas: Claim is
// used before delivery (and released when delivery fails so a platform retry
// is processed) and AllowRate implements a fixed window counter.
type ReplayGuard interface {
	Claim(ctx context.Context, key string, now time.Time, ttl time.Duration) (bool, error)
	Release(ctx context.Context, key string) error
	AllowRate(ctx context.Context, key string, limit int, now time.Time, window time.Duration) (bool, error)
}

// OSSGuard implements ReplayGuard with object-storage conditional writes.
// Dedup markers live under im/dedup/ and rate counters under im/ratelimit/.
type OSSGuard struct {
	OSS oss.StorageClient
}

const guardRetries = 4

func guardKey(prefix, key string) string {
	sum := sha256.Sum256([]byte(key))
	return prefix + hex.EncodeToString(sum[:]) + ".json"
}

type rateCounter struct {
	WindowStart int64 `json:"windowStart"` // unix nanoseconds
	Count       int   `json:"count"`
}

// Claim atomically records key until now+ttl. It returns true when this caller
// created or refreshed an expired marker (the message is new).
func (g *OSSGuard) Claim(ctx context.Context, key string, now time.Time, ttl time.Duration) (bool, error) {
	if g == nil || g.OSS == nil {
		return true, nil
	}
	objKey := guardKey("im/dedup/", key)
	expiry := now.Add(ttl).UTC().Format(time.RFC3339Nano)
	payload := []byte(expiry)
	for attempt := 0; attempt < guardRetries; attempt++ {
		meta, err := g.OSS.StatMeta(ctx, objKey)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return false, err
			}
			if err := g.OSS.PutObjectIfAbsent(ctx, objKey, payload); err != nil {
				if errors.Is(err, oss.ErrPreconditionFailed) {
					continue
				}
				return false, err
			}
			return true, nil
		}
		raw, err := g.OSS.GetObject(ctx, objKey)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			}
			return false, err
		}
		exp, parseErr := time.Parse(time.RFC3339Nano, string(raw))
		if parseErr == nil && now.Before(exp) {
			return false, nil
		}
		if meta.ETag == "" {
			// Unversioned backend: fall back to plain overwrite.
			if err := g.OSS.PutObject(ctx, objKey, payload); err != nil {
				return false, err
			}
			return true, nil
		}
		if err := g.OSS.PutObjectIfMatch(ctx, objKey, payload, meta.ETag); err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			}
			return false, err
		}
		return true, nil
	}
	return false, Errorf(http.StatusServiceUnavailable, "IM 去重状态并发更新，请重试")
}

// Release removes a claimed dedup marker so a failed delivery can be retried.
func (g *OSSGuard) Release(ctx context.Context, key string) error {
	if g == nil || g.OSS == nil {
		return nil
	}
	return g.OSS.DeleteObject(ctx, guardKey("im/dedup/", key))
}

// AllowRate atomically increments the fixed-window counter for key and reports
// whether the request is within limit.
func (g *OSSGuard) AllowRate(ctx context.Context, key string, limit int, now time.Time, window time.Duration) (bool, error) {
	if limit <= 0 {
		return true, nil
	}
	if g == nil || g.OSS == nil {
		return true, nil
	}
	objKey := guardKey("im/ratelimit/", key)
	windowNanos := int64(window)
	if windowNanos <= 0 {
		windowNanos = int64(time.Minute)
	}
	for attempt := 0; attempt < guardRetries; attempt++ {
		meta, err := g.OSS.StatMeta(ctx, objKey)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return false, err
			}
			raw, _ := json.Marshal(rateCounter{WindowStart: now.UnixNano(), Count: 1})
			if err := g.OSS.PutObjectIfAbsent(ctx, objKey, raw); err != nil {
				if errors.Is(err, oss.ErrPreconditionFailed) {
					continue
				}
				return false, err
			}
			return true, nil
		}
		raw, err := g.OSS.GetObject(ctx, objKey)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			}
			return false, err
		}
		var counter rateCounter
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &counter)
		}
		if counter.WindowStart == 0 || now.UnixNano()-counter.WindowStart >= windowNanos {
			counter = rateCounter{WindowStart: now.UnixNano(), Count: 1}
			payload, _ := json.Marshal(counter)
			if err := g.putIfMatchOrPlain(ctx, objKey, payload, meta.ETag); err != nil {
				if errors.Is(err, oss.ErrPreconditionFailed) {
					continue
				}
				return false, err
			}
			return true, nil
		}
		if counter.Count >= limit {
			return false, nil
		}
		counter.Count++
		payload, _ := json.Marshal(counter)
		if err := g.putIfMatchOrPlain(ctx, objKey, payload, meta.ETag); err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			}
			return false, err
		}
		return true, nil
	}
	return false, fmt.Errorf("IM 限流状态并发更新失败: %s", key)
}

func (g *OSSGuard) putIfMatchOrPlain(ctx context.Context, key string, payload []byte, etag string) error {
	if etag == "" {
		return g.OSS.PutObject(ctx, key, payload)
	}
	return g.OSS.PutObjectIfMatch(ctx, key, payload, etag)
}

var _ ReplayGuard = (*OSSGuard)(nil)
var _ = strconv.Itoa
