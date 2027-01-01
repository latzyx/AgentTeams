// Package solodev implements the "one-person development team" closed loop:
// requirement intake → role decomposition → execution with bounded self-heal →
// delivery → skill distillation → feedback-driven self-learning and reuse.
package solodev

import "time"

const (
	StatusIntake      = "intake"
	StatusPlanned     = "planned"
	StatusWorking     = "working"
	StatusVerifying   = "verifying"
	StatusDelivered   = "delivered"
	StatusDone        = "done"
	StatusNeedsHuman  = "needs_human"
	DefaultTeam       = "solo-dev-team"
	StateKey          = "enterprise/solo-dev.json"
	ProjectsRoot      = "enterprise/solo-dev/"
	MaxHealAttempts   = 2
	MaxStateDocSize   = 8 << 20
	StateLoadRetries  = 5
	StateSaveRetries  = 3
	MaxBodyBytes      = 64 << 10
)

// State is the persisted document for the closed loop.
type State struct {
	Version      int            `json:"version"`
	Team         string         `json:"team"`
	// Execution binds the project to the pluggable execution layer
	// (docs/design/solo-dev-team.zh-CN.md §12). Absent = embedded
	// in-document workspace.
	Execution    *ExecutionConfig `json:"execution,omitempty"`
	Requirements []*Requirement `json:"requirements"`
	Skills       []*Skill       `json:"skills"`
	Learning     []*Learning    `json:"learning"`
	Workspace    []*WorkspaceFile `json:"workspace"`
	// Refine holds the skill-refinement experiments of this project
	// (design doc §13). Absent on legacy documents; ensure() initializes.
	Refine []*RefineExperiment `json:"refine,omitempty"`
}

// Requirement is one intake item and its full closed-loop record.
type Requirement struct {
	ID            string    `json:"id"`
	Title         string    `json:"title"`
	Body          string    `json:"body"`
	Source        string    `json:"source"` // dashboard | im | demo | refine
	From          string    `json:"from,omitempty"`
	Tags          []string  `json:"tags"`
	Priority      string    `json:"priority"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
	SkillName     string    `json:"skillName,omitempty"`
	MatchedSkills []string  `json:"matchedSkills"`
	FeatureKey    string    `json:"featureKey,omitempty"`
	HealAttempts  int       `json:"healAttempts"`
	BlockReason   string    `json:"blockReason,omitempty"`
	// Session is the live execution-layer session of this requirement
	// (branch + sandbox). Absent = the embedded document workspace.
	Session       *ExecSession `json:"session,omitempty"`
	// RefineID / RefineRole link a requirement to a skill-refinement
	// experiment (design doc §13). Role is "base" | "probe-base" |
	// "probe-edit"; absent = a normal closed-loop requirement.
	RefineID      string    `json:"refineId,omitempty"`
	RefineRole    string    `json:"refineRole,omitempty"`
	Plan          []PlanStep `json:"plan"`
	Runs          []Run     `json:"runs"`
	Timeline      []Event   `json:"timeline"`
}

type PlanStep struct {
	Step       int      `json:"step"`
	Role       string   `json:"role"`
	Title      string   `json:"title"`
	Detail     string   `json:"detail,omitempty"`
	Acceptance []string `json:"acceptance"`
	SkillName  string   `json:"skillName,omitempty"`
}

type Run struct {
	Stage  string        `json:"stage"`
	Status string        `json:"status"` // ok | failed | healed
	Checks []CheckResult `json:"checks"`
	Fix    string        `json:"fix,omitempty"`
	At     time.Time     `json:"at"`
}

type CheckResult struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

type Event struct {
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Detail string    `json:"detail,omitempty"`
}

// Skill is the distilled, reusable team skill record.
type Skill struct {
	Name        string    `json:"name"`
	Version     int       `json:"version"`
	Path        string    `json:"path"`
	Description string    `json:"description"`
	// Cue is the Harness²-style applicability cue (design doc §13): when
	// this skill applies. Empty = the description carries it.
	Cue         string    `json:"cue,omitempty"`
	Tags        []string  `json:"tags"`
	Steps       []string  `json:"steps"`
	Lessons     []string  `json:"lessons"`
	ReuseCount  int       `json:"reuseCount"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// Learning records a lesson distilled from feedback, self-heal or reuse.
type Learning struct {
	ID            string    `json:"id"`
	RequirementID string    `json:"requirementId"`
	SkillName     string    `json:"skillName"`
	Kind          string    `json:"kind"` // feedback | self-heal | reuse
	Rating        int       `json:"rating,omitempty"`
	Summary       string    `json:"summary"`
	AppliedToSkill bool     `json:"appliedToSkill"`
	At            time.Time `json:"at"`
}

type WorkspaceFile struct {
	Path      string    `json:"path"`
	Content   string    `json:"content"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// RepoRef is the persisted repository source of a project execution binding
// (gitbroker semantics: kind remote / local-path / local-import /
// internal-bare; credentials stay referenced, never stored here).
type RepoRef struct {
	Kind string `json:"kind,omitempty"`
	URL  string `json:"url,omitempty"`
	Path string `json:"path,omitempty"`
}

// ExecutionConfig is the persisted execution-layer binding of a project.
// Absent means the project uses the embedded document workspace.
type ExecutionConfig struct {
	Layer      string  `json:"layer"`
	Source     RepoRef `json:"source,omitempty"`
	BaseBranch string  `json:"baseBranch,omitempty"`
}

// ExecSession is the persisted execution session of a requirement: the
// branch the loop opened and the sandbox backing it. ProcessID /
// Generation carry the harness runtime identity when a HarnessAdapter owns
// development (recovery semantics, section 12.5 of the design doc).
type ExecSession struct {
	ID         string `json:"id"`
	Branch     string `json:"branch"`
	BaseSHA    string `json:"baseSha,omitempty"`
	Head       string `json:"head,omitempty"`
	Sandbox    string `json:"sandbox,omitempty"`
	ProcessID  string `json:"processId,omitempty"`
	Generation int64  `json:"generation,omitempty"`
}

// Overview is the dashboard landing payload.
type Overview struct {
	Team          string            `json:"team"`
	Stages        []StageStat       `json:"stages"`
	Stats         Stats             `json:"stats"`
	RecentEvents  []TimelineEntry   `json:"recentEvents"`
	IntakeExample string            `json:"intakeExample"`
}

type StageStat struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Count int    `json:"count"`
}

type Stats struct {
	Requirements int `json:"requirements"`
	Done         int `json:"done"`
	Skills       int `json:"skills"`
	Learning     int `json:"learning"`
	Reuses       int `json:"reuses"`
	Heals        int `json:"heals"`
	NeedsHuman   int `json:"needsHuman"`
}

type TimelineEntry struct {
	RequirementID string    `json:"requirementId"`
	Title         string    `json:"title"`
	At            time.Time `json:"at"`
	Actor         string    `json:"actor"`
	Action        string    `json:"action"`
	Detail        string    `json:"detail,omitempty"`
}

func newState() *State {
	return newStateFor("")
}

// newStateFor builds the initial document for a solo-dev project. The empty
// project is the legacy single-project document and keeps DefaultTeam; a
// named project uses its own name as the skill-layer team so distillation
// lands in teams/<project>/skills/… when the Team CR exists.
func newStateFor(project string) *State {
	team := DefaultTeam
	if project != "" {
		team = project
	}
	return &State{
		Version:      1,
		Team:         team,
		Requirements: []*Requirement{},
		Skills:       []*Skill{},
		Learning:     []*Learning{},
		Workspace:    []*WorkspaceFile{},
	}
}

// StateKeyFor resolves the persisted document of a solo-dev project. The
// empty project maps to the legacy enterprise/solo-dev.json document; named
// projects get one document each under enterprise/solo-dev/ so concurrent
// conditional writes and 409 conflicts stay scoped per project.
func StateKeyFor(project string) string {
	if project == "" {
		return StateKey
	}
	return ProjectsRoot + project + ".json"
}

func (s *State) ensure() {
	if s.Version == 0 {
		s.Version = 1
	}
	if s.Team == "" {
		s.Team = DefaultTeam
	}
	if s.Requirements == nil {
		s.Requirements = []*Requirement{}
	}
	if s.Skills == nil {
		s.Skills = []*Skill{}
	}
	if s.Learning == nil {
		s.Learning = []*Learning{}
	}
	if s.Workspace == nil {
		s.Workspace = []*WorkspaceFile{}
	}
	if s.Refine == nil {
		s.Refine = []*RefineExperiment{}
	}
	for _, r := range s.Requirements {
		if r.Tags == nil {
			r.Tags = []string{}
		}
		if r.MatchedSkills == nil {
			r.MatchedSkills = []string{}
		}
		if r.Plan == nil {
			r.Plan = []PlanStep{}
		}
		if r.Runs == nil {
			r.Runs = []Run{}
		}
		if r.Timeline == nil {
			r.Timeline = []Event{}
		}
	}
	for _, sk := range s.Skills {
		if sk.Tags == nil {
			sk.Tags = []string{}
		}
		if sk.Steps == nil {
			sk.Steps = []string{}
		}
		if sk.Lessons == nil {
			sk.Lessons = []string{}
		}
		if sk.Path == "" {
			sk.Path = "teams/" + s.Team + "/skills/" + sk.Name + "/SKILL.md"
		}
	}
}
