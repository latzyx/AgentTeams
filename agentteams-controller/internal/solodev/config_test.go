package solodev

import (
	"context"
	"errors"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
)

func TestResolveEffectivePrecedence(t *testing.T) {
	RegisterAdapter(t)
	RegisterRefineProposer("fake-refiner", func() RefineProposer { return &fakeRefineProposer{} })
	env := EnvDefaults{ExecLayer: "git-sandbox", ExecRoot: "/srv/env-root", ExecRuntime: exec.RuntimeHarness, ExecAdapter: "env-adapter", RefineAdapter: "fake-refiner"}
	stored := RuntimeConfig{ExecLayer: "embedded", RefineAdapter: "fake-refiner"}
	eff := ResolveEffective(stored, env)

	// Stored overrides win over the environment.
	if eff.ExecLayer != exec.NameEmbedded || eff.Sources["execLayer"] != "stored" {
		t.Fatalf("execLayer: got %s / %s, want embedded / stored", eff.ExecLayer, eff.Sources["execLayer"])
	}
	if eff.RefineAdapter != "fake-refiner" || eff.Sources["refineAdapter"] != "stored" {
		t.Fatalf("refineAdapter: got %s / %s", eff.RefineAdapter, eff.Sources["refineAdapter"])
	}
	// Empty stored fields fall back to the environment.
	if eff.ExecRoot != "/srv/env-root" || eff.Sources["execRoot"] != "env" {
		t.Fatalf("execRoot fallback: got %s / %s", eff.ExecRoot, eff.Sources["execRoot"])
	}
	if eff.ExecAdapter != "env-adapter" || eff.Sources["execAdapter"] != "env" {
		t.Fatalf("execAdapter fallback: got %s / %s", eff.ExecAdapter, eff.Sources["execAdapter"])
	}
	if eff.ExecRuntime != exec.RuntimeBuiltin {
		t.Fatalf("harness on embedded layer must degrade to builtin, got %s", eff.ExecRuntime)
	}
	// The mixed scenario above (harness env on an embedded stored layer)
	// degrades loudly — exactly one warning is expected.
	if len(eff.Warnings) != 1 {
		t.Fatalf("layer-mismatch degrade must warn once: %v", eff.Warnings)
	}

	// Nothing stored anywhere resolves to display defaults.
	eff = ResolveEffective(RuntimeConfig{}, EnvDefaults{})
	if eff.ExecLayer != exec.NameEmbedded || eff.Sources["execLayer"] != "default" {
		t.Fatalf("default execLayer: got %s / %s", eff.ExecLayer, eff.Sources["execLayer"])
	}
	if eff.ExecRuntime != exec.RuntimeBuiltin || eff.Sources["execRuntime"] != "default" {
		t.Fatalf("default execRuntime: got %s / %s", eff.ExecRuntime, eff.Sources["execRuntime"])
	}
	if len(eff.Warnings) != 0 {
		t.Fatalf("default resolution must be warning-free: %v", eff.Warnings)
	}
}

func TestResolveEffectiveDegradesLoudly(t *testing.T) {
	// git-sandbox without any root degrades to embedded with a warning.
	eff := ResolveEffective(RuntimeConfig{ExecLayer: exec.NameGitSandbox}, EnvDefaults{})
	if eff.ExecLayer != exec.NameEmbedded || len(eff.Warnings) != 1 {
		t.Fatalf("git-sandbox without root: got %s, warnings %v", eff.ExecLayer, eff.Warnings)
	}

	// Harness runtime needs the git layer, an adapter name and a
	// registered adapter — each violation degrades to builtin, loudly.
	RegisterAdapter(t)
	cases := []struct {
		name    string
		stored  RuntimeConfig
		env     EnvDefaults
		runtime string
		warns   int
	}{
		{"layer-mismatch", RuntimeConfig{ExecRuntime: exec.RuntimeHarness, ExecAdapter: "fake-harness"}, EnvDefaults{}, exec.RuntimeBuiltin, 1},
		{"missing-adapter-name", RuntimeConfig{ExecLayer: exec.NameGitSandbox, ExecRoot: "/srv/rt", ExecRuntime: exec.RuntimeHarness}, EnvDefaults{}, exec.RuntimeBuiltin, 1},
		{"unregistered-adapter", RuntimeConfig{ExecLayer: exec.NameGitSandbox, ExecRoot: "/srv/rt", ExecRuntime: exec.RuntimeHarness, ExecAdapter: "ghost"}, EnvDefaults{}, exec.RuntimeBuiltin, 1},
		{"happy", RuntimeConfig{ExecLayer: exec.NameGitSandbox, ExecRoot: "/srv/rt", ExecRuntime: exec.RuntimeHarness, ExecAdapter: "fake-harness"}, EnvDefaults{}, exec.RuntimeHarness, 0},
	}
	for _, tc := range cases {
		eff := ResolveEffective(tc.stored, tc.env)
		if eff.ExecRuntime != tc.runtime || len(eff.Warnings) != tc.warns {
			t.Fatalf("%s: runtime %s, warnings %v (want %s/%d)", tc.name, eff.ExecRuntime, eff.Warnings, tc.runtime, tc.warns)
		}
	}

	// An unregistered refine proposer keeps manual proposals, loudly.
	eff = ResolveEffective(RuntimeConfig{RefineAdapter: "ghost-refiner"}, EnvDefaults{})
	if eff.RefineAdapter != "" || len(eff.Warnings) != 1 {
		t.Fatalf("ghost refiner: got %q, warnings %v", eff.RefineAdapter, eff.Warnings)
	}
}

// RegisterAdapter registers a fake harness adapter for the test binary.
func RegisterAdapter(t *testing.T) {
	t.Helper()
	exec.RegisterAdapter("fake-harness", func() exec.HarnessAdapter { return configTestHarness{} })
}

type configTestHarness struct{}

func (configTestHarness) RuntimeName() string { return "fake-harness" }
func (configTestHarness) StartRuntime(context.Context, exec.StartSpec) (exec.RuntimeHandle, error) {
	return exec.RuntimeHandle{Runtime: "fake-harness", ProcessID: "proc-x"}, nil
}
func (configTestHarness) Health(context.Context, exec.RuntimeHandle) exec.HealthStatus {
	return exec.HealthStatus{Status: "ok"}
}
func (configTestHarness) RunRequirement(context.Context, exec.RuntimeHandle, exec.RequirementJob) (exec.RunReceipt, error) {
	return exec.RunReceipt{OK: true, ProcessID: "proc-x", SessionID: "native-1"}, nil
}
func (configTestHarness) Resume(context.Context, exec.RuntimeHandle, string, int64) error { return nil }

func TestBuildLayerSelection(t *testing.T) {
	if layer, err := BuildLayer(EffectiveConfig{ExecLayer: "off"}); layer != nil || err != nil {
		t.Fatalf("off: got %v, %v", layer, err)
	}
	if layer, err := BuildLayer(EffectiveConfig{ExecLayer: exec.NameEmbedded}); err != nil || layer == nil || layer.Enabled() {
		t.Fatalf("embedded: got %v, %v", layer, err)
	}
	layer, err := BuildLayer(EffectiveConfig{ExecLayer: exec.NameGitSandbox, ExecRoot: "/srv/rt"})
	if err != nil {
		t.Fatalf("git-sandbox: %v", err)
	}
	if _, ok := layer.(*exec.GitSandbox); !ok {
		t.Fatalf("git-sandbox must build a GitSandbox, got %T", layer)
	}
	if _, err := BuildLayer(EffectiveConfig{ExecLayer: exec.NameGitSandbox}); err == nil {
		t.Fatal("git-sandbox without root must fail loudly")
	}
}

func TestApplyRuntimeSwapsLayerAndRefiner(t *testing.T) {
	RegisterAdapter(t)
	RegisterRefineProposer("fake-refiner", func() RefineProposer { return &fakeRefineProposer{} })
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)

	// embedded by default; apply git-sandbox+harness with a refiner.
	eff := ResolveEffective(RuntimeConfig{
		ExecLayer: exec.NameGitSandbox, ExecRoot: "/srv/rt",
		ExecRuntime: exec.RuntimeHarness, ExecAdapter: "fake-harness",
		RefineAdapter: "fake-refiner",
	}, EnvDefaults{})
	if err := svc.ApplyRuntime(eff); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if svc.Exec == nil || !svc.Exec.Enabled() || svc.Exec.Name() != exec.NameGitSandbox {
		t.Fatalf("layer not swapped: %v", svc.Exec)
	}
	if svc.Refiner == nil {
		t.Fatal("refiner not swapped")
	}

	// Applying "off" detaches both.
	if err := svc.ApplyRuntime(ResolveEffective(RuntimeConfig{ExecLayer: "off"}, EnvDefaults{})); err != nil {
		t.Fatalf("apply off: %v", err)
	}
	if svc.Exec != nil || svc.Refiner != nil {
		t.Fatalf("off must detach layer and refiner, got %v / %v", svc.Exec, svc.Refiner)
	}
}

func TestValidateRuntimeConfigInput(t *testing.T) {
	if err := ValidateRuntimeConfigInput(RuntimeConfigInput{ExecLayer: "k8s"}, EnvDefaults{}); err == nil {
		t.Fatal("unknown execLayer must be rejected")
	}
	if err := ValidateRuntimeConfigInput(RuntimeConfigInput{ExecRuntime: "sdk"}, EnvDefaults{}); err == nil {
		t.Fatal("unknown execRuntime must be rejected")
	}
	if err := ValidateRuntimeConfigInput(RuntimeConfigInput{ExecLayer: exec.NameGitSandbox}, EnvDefaults{}); err == nil {
		t.Fatal("git-sandbox without root must be rejected")
	}
	if err := ValidateRuntimeConfigInput(RuntimeConfigInput{ExecLayer: exec.NameGitSandbox}, EnvDefaults{ExecRoot: "/srv/env-root"}); err != nil {
		t.Fatalf("env root fallback: %v", err)
	}
	if err := ValidateRuntimeConfigInput(RuntimeConfigInput{ExecLayer: exec.NameGitSandbox, ExecRoot: "/srv/rt"}, EnvDefaults{}); err != nil {
		t.Fatalf("explicit root: %v", err)
	}
}

func TestConfigStoreRoundTrip(t *testing.T) {
	ctx := context.Background()

	// Memory store.
	mem := NewMemoryConfigStore()
	cfg, err := mem.LoadConfig(ctx)
	if err != nil || cfg != (RuntimeConfig{}) {
		t.Fatalf("empty memory config: %v / %v", cfg, err)
	}
	stored := RuntimeConfig{ExecLayer: exec.NameGitSandbox, ExecRoot: "/srv/rt", UpdatedBy: "admin"}
	if err := mem.SaveConfig(ctx, stored); err != nil {
		t.Fatalf("memory save: %v", err)
	}
	if cfg, err = mem.LoadConfig(ctx); err != nil || cfg.ExecRoot != "/srv/rt" {
		t.Fatalf("memory roundtrip: %v / %v", cfg, err)
	}

	// OSS store: conditional writes over the fake backend, outside the
	// per-project root so Projects() never lists the document.
	fake := ossfake.NewMemory()
	ossStore := NewOSSConfigStore(fake)
	cfg, err = ossStore.LoadConfig(ctx)
	if err != nil || cfg != (RuntimeConfig{}) {
		t.Fatalf("empty oss config: %v / %v", cfg, err)
	}
	if err := ossStore.SaveConfig(ctx, stored); err != nil {
		t.Fatalf("oss save: %v", err)
	}
	if cfg, err = ossStore.LoadConfig(ctx); err != nil || cfg.ExecLayer != exec.NameGitSandbox {
		t.Fatalf("oss roundtrip: %v / %v", cfg, err)
	}
	if err := fake.Stat(ctx, ConfigKey); err != nil {
		t.Fatalf("config document key: %v", err)
	}
	if projects, err := (&OSSStore{OSS: fake}).Projects(ctx); err != nil || len(projects) != 0 {
		t.Fatalf("config document leaked into project list: %v / %v", projects, err)
	}
}

func TestStoredOfNilStore(t *testing.T) {
	cfg, err := storedOf(context.Background(), nil)
	if err != nil || cfg != (RuntimeConfig{}) {
		t.Fatalf("nil store must mean nothing stored: %v / %v", cfg, err)
	}
	if _, err := storedOf(context.Background(), brokenConfigStore{}); err == nil {
		t.Fatal("store errors must propagate")
	}
}

type brokenConfigStore struct{}

func (brokenConfigStore) LoadConfig(context.Context) (RuntimeConfig, error) {
	return RuntimeConfig{}, errors.New("boom")
}
func (brokenConfigStore) SaveConfig(context.Context, RuntimeConfig) error {
	return errors.New("boom")
}
