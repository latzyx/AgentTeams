package solodev

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
)

// Runtime configuration maintained from the dashboard backend (后端配置可维护):
// the solo-dev closed loop used to read its execution-layer and refine
// settings only from environment variables. This file adds a persisted,
// dashboard-editable configuration document with clear precedence:
//
//	后台已保存的配置 > 环境变量 > 内置默认值
//
// A non-empty stored field overrides the environment; clearing the field
// (empty value) falls back to the environment again. Nothing stored means
// the process behaves exactly as before — zero change by default.

// ConfigKey is the deployment-global configuration document, outside the
// per-project root (enterprise/solo-dev/) so Projects() never lists it.
const ConfigKey = "enterprise/solo-dev-config.json"

// RuntimeConfig is the stored dashboard-maintainable configuration. The
// Updated* fields are server-managed metadata, never client input.
type RuntimeConfig struct {
	ExecLayer     string    `json:"execLayer,omitempty"`     // embedded | git-sandbox | off
	ExecRoot      string    `json:"execRoot,omitempty"`      // git-sandbox mirrors/worktrees root
	ExecRuntime   string    `json:"execRuntime,omitempty"`   // builtin | harness
	ExecAdapter   string    `json:"execAdapter,omitempty"`   // harness adapter name
	RefineAdapter string    `json:"refineAdapter,omitempty"` // refine proposer name
	UpdatedAt     time.Time `json:"updatedAt,omitempty"`
	UpdatedBy     string    `json:"updatedBy,omitempty"`
}

// EnvDefaults captures the process environment at startup: the fallback
// layer of the precedence chain and what the GET view reports as "环境变量".
type EnvDefaults struct {
	ExecLayer     string
	ExecRoot      string
	ExecRuntime   string
	ExecAdapter   string
	RefineAdapter string
}

// EnvDefaultsFromOS reads the solo-dev environment variables.
func EnvDefaultsFromOS() EnvDefaults {
	return EnvDefaults{
		ExecLayer:     os.Getenv(exec.EnvName),
		ExecRoot:      os.Getenv(exec.EnvRoot),
		ExecRuntime:   os.Getenv(exec.EnvRuntime),
		ExecAdapter:   os.Getenv(exec.EnvAdapter),
		RefineAdapter: os.Getenv(EnvRefineAdapter),
	}
}

// EnvVarNames maps configuration fields to the environment variables they
// fall back to (for the dashboard configuration view).
func EnvVarNames() map[string]string {
	return map[string]string{
		"execLayer":     exec.EnvName,
		"execRoot":      exec.EnvRoot,
		"execRuntime":   exec.EnvRuntime,
		"execAdapter":   exec.EnvAdapter,
		"refineAdapter": EnvRefineAdapter,
	}
}

// EffectiveConfig is the resolved configuration actually in effect, with
// per-field provenance and loud degrade warnings (guardrail 3: a degraded
// setting is reported, never silently ignored).
type EffectiveConfig struct {
	ExecLayer     string            `json:"execLayer"`
	ExecRoot      string            `json:"execRoot,omitempty"`
	ExecRuntime   string            `json:"execRuntime"`
	ExecAdapter   string            `json:"execAdapter,omitempty"`
	RefineAdapter string            `json:"refineAdapter,omitempty"`
	Sources       map[string]string `json:"sources"`
	Warnings      []string          `json:"warnings,omitempty"`
}

// ConfigStore persists the global RuntimeConfig document. Conflicts follow
// the same bounded-retry + loud-exhaustion contract as state documents.
type ConfigStore interface {
	LoadConfig(ctx context.Context) (RuntimeConfig, error)
	SaveConfig(ctx context.Context, cfg RuntimeConfig) error
}

// NewOSSConfigStore binds the configuration document to object storage.
func NewOSSConfigStore(client oss.StorageClient) *OSSConfigStore {
	return &OSSConfigStore{OSS: client}
}

// OSSConfigStore keeps enterprise/solo-dev-config.json under conditional
// writes; exhausted retries surface 409, never a silent overwrite.
type OSSConfigStore struct {
	OSS oss.StorageClient
}

func (s *OSSConfigStore) LoadConfig(ctx context.Context) (RuntimeConfig, error) {
	if _, err := s.OSS.StatMeta(ctx, ConfigKey); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RuntimeConfig{}, nil
		}
		return RuntimeConfig{}, err
	}
	raw, err := s.OSS.GetObject(ctx, ConfigKey)
	if err != nil {
		return RuntimeConfig{}, err
	}
	var cfg RuntimeConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return RuntimeConfig{}, err
	}
	return cfg, nil
}

func (s *OSSConfigStore) SaveConfig(ctx context.Context, cfg RuntimeConfig) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < StateSaveRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 100 * time.Millisecond)
		}
		var perr error
		if current, serr := s.OSS.StatMeta(ctx, ConfigKey); serr == nil {
			perr = s.OSS.PutObjectIfMatch(ctx, ConfigKey, raw, current.ETag)
		} else if errors.Is(serr, os.ErrNotExist) {
			perr = s.OSS.PutObjectIfAbsent(ctx, ConfigKey, raw)
		} else {
			return serr
		}
		if perr == nil {
			return nil
		}
		if errors.Is(perr, oss.ErrPreconditionFailed) {
			lastErr = perr
			continue
		}
		if errors.Is(perr, oss.ErrConditionalUnsupported) {
			return errorf(http.StatusInternalServerError, "对象存储不支持条件写入")
		}
		return perr
	}
	return errorf(http.StatusConflict, "一人团队运行配置已被并发修改，请刷新后重试：%v", lastErr)
}

// MemoryConfigStore is the no-object-storage fallback (and test double):
// the configuration survives in memory until restart.
type MemoryConfigStore struct {
	mu  sync.Mutex
	cfg RuntimeConfig
	has bool
}

func NewMemoryConfigStore() *MemoryConfigStore { return &MemoryConfigStore{} }

func (s *MemoryConfigStore) LoadConfig(_ context.Context) (RuntimeConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg, nil
}

func (s *MemoryConfigStore) SaveConfig(_ context.Context, cfg RuntimeConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
	s.has = true
	return nil
}

// Stored tells tests whether a document exists.
func (s *MemoryConfigStore) Stored() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.has
}

// ── Resolution ─────────────────────────────────────────────────────────

// ResolveEffective merges stored configuration, environment defaults and
// built-in defaults, then degrades misconfigurations loudly: an infeasible
// selection falls back with a warning instead of failing requests later.
func ResolveEffective(stored RuntimeConfig, env EnvDefaults) EffectiveConfig {
	eff := EffectiveConfig{Sources: map[string]string{}}
	pick := func(storedVal, envVal, deflt string) (string, string) {
		switch {
		case strings.TrimSpace(storedVal) != "":
			return strings.TrimSpace(storedVal), "stored"
		case envVal != "":
			return envVal, "env"
		default:
			return deflt, "default"
		}
	}
	eff.ExecLayer, eff.Sources["execLayer"] = pick(stored.ExecLayer, env.ExecLayer, "")
	eff.ExecRoot, eff.Sources["execRoot"] = pick(stored.ExecRoot, env.ExecRoot, "")
	eff.ExecRuntime, eff.Sources["execRuntime"] = pick(stored.ExecRuntime, env.ExecRuntime, exec.RuntimeBuiltin)
	eff.ExecAdapter, eff.Sources["execAdapter"] = pick(stored.ExecAdapter, env.ExecAdapter, "")
	eff.RefineAdapter, eff.Sources["refineAdapter"] = pick(stored.RefineAdapter, env.RefineAdapter, "")

	// Display defaults: "" means the embedded in-document workspace.
	if eff.ExecLayer == "" {
		eff.ExecLayer = exec.NameEmbedded
	}

	// Degrade path 1: git-sandbox without a root cannot open mirrors.
	if eff.ExecLayer == exec.NameGitSandbox && eff.ExecRoot == "" {
		eff.ExecLayer = exec.NameEmbedded
		eff.Warnings = append(eff.Warnings,
			"执行层 git-sandbox 缺少根目录（execRoot / "+exec.EnvRoot+"），已回退 embedded")
	}

	// Degrade path 2: the harness runtime only applies on the git layer
	// with a registered adapter; anything else stays with the builtin
	// deterministic executor (same semantics as the startup wiring).
	if eff.ExecRuntime == exec.RuntimeHarness {
		switch {
		case eff.ExecLayer != exec.NameGitSandbox:
			eff.ExecRuntime = exec.RuntimeBuiltin
			eff.Warnings = append(eff.Warnings,
				"harness 运行时仅在 git-sandbox 执行层下生效，当前执行层为 "+eff.ExecLayer+"，已回退 builtin")
		case eff.ExecAdapter == "":
			eff.ExecRuntime = exec.RuntimeBuiltin
			eff.Warnings = append(eff.Warnings,
				"harness 运行时未指定适配器（execAdapter），已回退 builtin")
		case exec.Adapter(eff.ExecAdapter) == nil:
			eff.ExecRuntime = exec.RuntimeBuiltin
			eff.Warnings = append(eff.Warnings,
				"harness 适配器 "+eff.ExecAdapter+" 未注册，已回退 builtin")
		}
	}

	// Degrade path 3: an unregistered refine proposer keeps manual proposals.
	if eff.RefineAdapter != "" && RefineProposerByName(eff.RefineAdapter) == nil {
		eff.RefineAdapter = ""
		eff.Warnings = append(eff.Warnings,
			"技能精炼提案器 "+stored.RefineAdapter+" 未注册，提案保持人工")
	}
	return eff
}

// BuildLayer constructs the execution layer for an effective configuration.
// "off" yields (nil, nil) — the loop keeps its embedded workspace with no
// layer attached, exactly like the historical env-only selection.
func BuildLayer(eff EffectiveConfig) (exec.Layer, error) {
	switch eff.ExecLayer {
	case exec.NameGitSandbox:
		if eff.ExecRoot == "" {
			return nil, errorf(400, "执行层 git-sandbox 需要 execRoot（%s）", exec.EnvRoot)
		}
		layer := exec.NewGitSandbox(eff.ExecRoot)
		if eff.ExecRuntime == exec.RuntimeHarness && eff.ExecAdapter != "" {
			if adapter := exec.Adapter(eff.ExecAdapter); adapter != nil {
				layer.SetHarness(adapter, true)
			}
		}
		return layer, nil
	case "off":
		return nil, nil
	default:
		return exec.Embedded{}, nil
	}
}

// ApplyRuntime swaps the root service's execution layer and refine proposer
// to the given effective configuration. Requests scoped after the swap pick
// the new layer up; operations already in flight keep the layer object they
// captured. Layer failures and mid-flight layer removals surface as
// needs_human through the engine's existing error paths — never silent
// success (guardrail 3).
func (s *Service) ApplyRuntime(eff EffectiveConfig) error {
	layer, err := BuildLayer(eff)
	if err != nil {
		return err
	}
	s.Exec = layer
	if eff.RefineAdapter != "" {
		s.Refiner = RefineProposerByName(eff.RefineAdapter)
	} else {
		s.Refiner = nil
	}
	return nil
}

// ── Input validation ───────────────────────────────────────────────────

// RuntimeConfigInput is the PUT body: configuration fields only; the
// server stamps UpdatedAt/UpdatedBy itself.
type RuntimeConfigInput struct {
	ExecLayer     string `json:"execLayer,omitempty"`
	ExecRoot      string `json:"execRoot,omitempty"`
	ExecRuntime   string `json:"execRuntime,omitempty"`
	ExecAdapter   string `json:"execAdapter,omitempty"`
	RefineAdapter string `json:"refineAdapter,omitempty"`
}

// ValidateRuntimeConfigInput rejects values the loop can never honor. The
// environment provides the git-sandbox root fallback when the input leaves
// it empty.
func ValidateRuntimeConfigInput(in RuntimeConfigInput, env EnvDefaults) error {
	switch strings.TrimSpace(in.ExecLayer) {
	case "", exec.NameEmbedded, exec.NameGitSandbox, "off":
	default:
		return errorf(400, "execLayer 仅支持 embedded / git-sandbox / off：%s", in.ExecLayer)
	}
	switch strings.TrimSpace(in.ExecRuntime) {
	case "", exec.RuntimeBuiltin, exec.RuntimeHarness:
	default:
		return errorf(400, "execRuntime 仅支持 builtin / harness：%s", in.ExecRuntime)
	}
	if strings.TrimSpace(in.ExecLayer) == exec.NameGitSandbox &&
		strings.TrimSpace(in.ExecRoot) == "" && env.ExecRoot == "" {
		return errorf(400, "执行层 git-sandbox 需要 execRoot（或环境变量 %s）", exec.EnvRoot)
	}
	return nil
}

// storedOf reads the stored configuration; a nil store means "nothing
// stored" (deployment without configuration maintenance).
func storedOf(ctx context.Context, store ConfigStore) (RuntimeConfig, error) {
	if store == nil {
		return RuntimeConfig{}, nil
	}
	return store.LoadConfig(ctx)
}
