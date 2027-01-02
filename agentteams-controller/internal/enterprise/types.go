package enterprise

// Department is one node of the synced enterprise organization tree.
type Department struct {
	ID       int    `json:"id"`
	ParentID int    `json:"parentId"`
	Name     string `json:"name"`
	Order    int    `json:"order"`
}

// Rule grants access to members whose primary department matches DepartmentID.
type Rule struct {
	DepartmentID    int      `json:"departmentId"`
	Teams           []string `json:"teams,omitempty"`
	Workers         []string `json:"workers,omitempty"`
	PermissionLevel int      `json:"permissionLevel,omitempty"`
}

// Member is one synced directory user bound to a Human CR.
type Member struct {
	DepartmentID    int      `json:"departmentId"`
	Teams           []string `json:"teams,omitempty"`
	Workers         []string `json:"workers,omitempty"`
	PermissionLevel int      `json:"permissionLevel"`
	Name            string   `json:"name"`
	UserID          string   `json:"userId"`
	Human           string   `json:"human"`
	Position        string   `json:"position,omitempty"`
	Phase           string   `json:"phase,omitempty"`
	Active          bool     `json:"active"`
	Leader          bool     `json:"leader,omitempty"`
	// SourceID identifies the configured sync source that owns this member.
	// Empty for members synced by the legacy WeCom organization sync.
	SourceID string `json:"sourceId,omitempty"`
}

// Organization is the GET /organization payload.
type Organization struct {
	Departments  []Department `json:"departments"`
	Members      []Member     `json:"members"`
	Rules        []Rule       `json:"rules"`
	Incomplete   bool         `json:"incomplete,omitempty"`
	PendingRules []Rule       `json:"pendingRules,omitempty"`
	SyncNotice   string       `json:"syncNotice,omitempty"`
	SyncedAt     string       `json:"syncedAt,omitempty"`
	// Owner token stays private; admins may see the operation for recovery.
	SyncOperationKind      string `json:"syncOperationKind,omitempty"`
	SyncOperationStartedAt string `json:"syncOperationStartedAt,omitempty"`
}

// Change is one member transition in a sync preview.
type Change struct {
	Action string  `json:"action"`
	Before *Member `json:"before,omitempty"`
	After  Member  `json:"after"`
}

// Plan is the POST /organization/preview payload and the body stored in the
// preview revision checked by /organization/sync.
type Plan struct {
	Revision          string       `json:"revision"`
	Departments       []Department `json:"departments"`
	Changes           []Change     `json:"changes"`
	Removed           []Department `json:"removed"`
	Total             int          `json:"total"`
	Rules             []Rule       `json:"rules"`
	Issues            []string     `json:"issues"`
	NeedsConfirmation bool         `json:"needsConfirmation"`
}

// EndpointVersion is one staged/published endpoint release.
type EndpointVersion struct {
	Version   string `json:"version"`
	Target    string `json:"target,omitempty"`
	Worker    string `json:"worker,omitempty"`
	Note      string `json:"note,omitempty"`
	Image     string `json:"image,omitempty"`
	CreatedAt string `json:"createdAt"`
	// WorkerKeyRef references the Worker invocation key in the secret store;
	// the key material itself is never persisted in the state document.
	WorkerKeyRef string `json:"workerKeyRef,omitempty"`
}

// EndpointKey is one issued caller key. Only its hash is persisted.
type EndpointKey struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Expires string `json:"expires"`
	Hash    string `json:"hash,omitempty"`
}

// Endpoint is one production service release lane.
type Endpoint struct {
	Name          string            `json:"name"`
	Active        string            `json:"active"`
	Enabled       bool              `json:"enabled"`
	Previous      string            `json:"previous,omitempty"`
	Revision      string            `json:"revision"`
	Departments   []int             `json:"departments,omitempty"`
	MaxConcurrent int               `json:"maxConcurrent"`
	Versions      []EndpointVersion `json:"versions"`
	Keys          []EndpointKey     `json:"keys,omitempty"`
}

// ToolPolicy is one worker's MCP tool-level authorization.
type ToolPolicy struct {
	Server   string   `json:"server"`
	Worker   string   `json:"worker"`
	Tools    []string `json:"tools"`
	Revision string   `json:"revision"`
}

// VPC is an enterprise cloud VPC attachment.
type VPC struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CIDR      string `json:"cidr"`
	Region    string `json:"region"`
	Provider  string `json:"provider"`
	Status    string `json:"status"`
	CreatedAt string `json:"createdAt"`
}

// RemoteAgent is an externally hosted agent adopted without changing its
// runtime environment.
type RemoteAgent struct {
	Name         string `json:"name"`
	Runtime      string `json:"runtime"`
	Endpoint     string `json:"endpoint"`
	Token        string `json:"token,omitempty"`
	TokenRef     string `json:"tokenRef,omitempty"`
	VPCID        string `json:"vpcId,omitempty"`
	KeepRuntime  bool   `json:"keepRuntime"`
	Status       string `json:"status"`
	RegisteredAt string `json:"registeredAt"`
}

// CustomImage is a hosted high-code agent image.
type CustomImage struct {
	Name      string `json:"name"`
	Image     string `json:"image"`
	Digest    string `json:"digest,omitempty"`
	Endpoint  string `json:"endpoint,omitempty"`
	Status    string `json:"status"`
	CreatedAt string `json:"createdAt"`
}

// AutoscalePolicy controls session-driven worker elasticity.
type AutoscalePolicy struct {
	Enabled              bool `json:"enabled"`
	MinWorkers           int  `json:"minWorkers"`
	MaxWorkers           int  `json:"maxWorkers"`
	TargetConcurrency    int  `json:"targetConcurrency"`
	ScaleIntervalSeconds int  `json:"scaleIntervalSeconds"`
}

// State is the persisted enterprise state document.
type State struct {
	// SyncOperation is a durable, non-expiring coordination guard shared by
	// all controllers. An interrupted owner must be recovered by an operator.
	SyncOperation *SyncOperationState  `json:"syncOperation,omitempty"`
	Revision      string               `json:"revision,omitempty"`
	Departments   []Department         `json:"departments"`
	Members       []Member             `json:"members"`
	Rules         []Rule               `json:"rules"`
	PendingRules  []Rule               `json:"pendingRules,omitempty"`
	Incomplete    bool                 `json:"incomplete,omitempty"`
	SyncNotice    string               `json:"syncNotice,omitempty"`
	SyncedAt      string               `json:"syncedAt,omitempty"`
	Policies      []ToolPolicy         `json:"policies,omitempty"`
	Endpoints     map[string]*Endpoint `json:"endpoints,omitempty"`
	VPCCounter    int                  `json:"vpcCounter,omitempty"`
	VPCs          []VPC                `json:"vpcs,omitempty"`
	RemoteAgents  []RemoteAgent        `json:"remoteAgents,omitempty"`
	Images        []CustomImage        `json:"images,omitempty"`
	Autoscale     AutoscalePolicy      `json:"autoscale"`
	AgentShares   []AgentShare         `json:"agentShares,omitempty"`

	// Multi-source directory sync configuration and run history. Credentials
	// live in SecretStore, never in the state document.
	SyncSources       map[string]*SyncSource    `json:"syncSources,omitempty"`
	SyncRuns          []SyncRun                 `json:"syncRuns,omitempty"`
	SyncDepartmentIDs map[string]map[string]int `json:"syncDepartmentIds,omitempty"`

	// etag is the object-storage version the state was loaded from (empty
	// when the document did not exist yet). Save uses it for conditional
	// writes; it is never serialized into the document.
	etag string
	// persisted reports whether the document existed in storage at load
	// time. Save creates a missing document with an If-None-Match write so
	// two replicas cannot both initialize state.
	persisted bool
}

// SyncOperationState is stored only in the coordination document.
type SyncOperationState struct {
	Owner     string `json:"owner"`
	Kind      string `json:"kind"`
	StartedAt string `json:"startedAt"`
}

// Agent sharing kinds and permissions. Enterprise agents can be shared with
// one or more teams; sharing is additive to the existing accessibleTeams /
// accessibleWorkers and WeCom rule scopes.
const (
	AgentKindWorker  = "worker"
	AgentKindManaged = "managed"

	SharePermissionRead = "read"
	SharePermissionUse  = "use"
)

// AgentShare grants one team visibility (read) or usage (use) of an
// enterprise agent (Worker or managed Agent). Every share carries its own
// optimistic-concurrency revision.
type AgentShare struct {
	AgentKind  string `json:"agentKind"`
	AgentName  string `json:"agentName"`
	Team       string `json:"team"`
	Permission string `json:"permission"`
	Revision   string `json:"revision"`
	CreatedAt  string `json:"createdAt,omitempty"`
	UpdatedAt  string `json:"updatedAt,omitempty"`
}

// SharedAgentResource is one effective shared agent in GET /resources.
type SharedAgentResource struct {
	AgentKind  string   `json:"agentKind"`
	AgentName  string   `json:"agentName"`
	Permission string   `json:"permission"`
	Teams      []string `json:"teams"`
}

// Resources is the GET /resources payload used by the dashboard forms.
type Resources struct {
	Teams   []string          `json:"teams"`
	Workers []WorkerResource  `json:"workers"`
	Targets map[string]string `json:"targets"`
	// DeployTargets holds only remote/managed deployment targets and
	// MCPServers lists MCP server names separately, avoiding the implicit
	// mixed-name contract of Targets (kept for dashboard compatibility).
	DeployTargets map[string]string `json:"deployTargets"`
	MCPServers    []string          `json:"mcpServers"`
	WeCom         bool              `json:"wecom"`
	// SyncSources counts configured multi-source directory sync sources so
	// the dashboard can enable the organization page without WeCom.
	SyncSources         int                   `json:"syncSources"`
	SyncIntervalSeconds int                   `json:"syncIntervalSeconds"`
	SharedAgents        []SharedAgentResource `json:"sharedAgents"`
}

// WorkerResource is one worker row in /resources.
type WorkerResource struct {
	Name       string `json:"name"`
	Published  bool   `json:"published"`
	Shared     bool   `json:"shared,omitempty"`
	Permission string `json:"permission,omitempty"`
}

// SessionView is the GET /sessions row.
type SessionView struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	DisplayName string `json:"displayName"`
	UserID      string `json:"userId"`
	Issued      string `json:"issued"`
	Expires     string `json:"expires"`
}
