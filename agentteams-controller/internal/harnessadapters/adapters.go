// Package harnessadapters is the build-time injection seam for solo-dev
// execution-layer harness adapters (docs/design/solo-dev-team.zh-CN.md
// §14). Core ships zero adapters (pinned by the exec package tests) —
// adapter implementations live in their independent Harness repositories
// and register through exec.RegisterAdapter at init time.
//
// How to inject a harness adapter into the controller build:
//
//  1. Vendor the harness repo as a git submodule pinned to its tested
//     release, e.g. agentteams-harness-codex/, exposing a Go package whose
//     init() calls exec.RegisterAdapter("codex", func() exec.HarnessAdapter
//     { return codexadapter.New(...) }) — see the adapter skeleton in
//     design doc §14.2. The package must import no model SDK into Core
//     beyond what its own module carries.
//  2. Add ONE blank import to this file, e.g.:
//
//	import _ "github.com/agentteams-group/agentteams-harness-codex/solodev"
//
//  3. Select it at runtime with AGENTTEAMS_SOLODEV_EXEC_RUNTIME=harness and
//     AGENTTEAMS_SOLODEV_EXEC_ADAPTER=codex (solodev_routes.go degrades to
//     the built-in deterministic executor with a log line when the name is
//     not registered).
//
// Before merging, run the conformance kit from the harness repo's tests
// (internal/solodev/exec/admittance) and the §14.3 acceptance checklist;
// the full §7 admission acceptance stays with the harness repo's live
// environment.
package harnessadapters
