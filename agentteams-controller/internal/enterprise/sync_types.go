package enterprise

// Sync source kinds. Each kind groups providers with the same transport
// family; adapters register themselves under kind + "/" + provider.
const (
	SyncKindIM       = "im"
	SyncKindDatabase = "database"
	SyncKindAPI      = "api"
)

// Sync run triggers and statuses.
const (
	SyncTriggerManual   = "manual"
	SyncTriggerSchedule = "schedule"

	SyncStatusSucceeded = "succeeded"
	SyncStatusFailed    = "failed"
	SyncStatusPreview   = "preview"
)

// SyncSource is a configured external directory source. The copy persisted in
// the enterprise state document never contains credential values; only
// CredentialFields (names) is persisted. Credentials live in SecretStore
// under a source-scoped reference.
type SyncSource struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	Kind     string `json:"kind"`     // im | database | api
	Provider string `json:"provider"` // provider name registered for Kind
	Enabled  bool   `json:"enabled"`

	// Options carries provider-specific non-secret settings (endpoints,
	// queries, JSON paths, root department, ...). Secret material belongs in
	// Credentials.
	Options map[string]string `json:"options,omitempty"`

	// Mapping maps logical directory fields to provider fields/columns.
	Mapping SyncMapping `json:"mapping"`
	// Scope restricts which departments/users are synchronised.
	Scope SyncScope `json:"scope"`
	// Schedule controls automatic execution.
	Schedule SyncSchedule `json:"schedule"`

	// CredentialFields lists configured credential names (never values).
	CredentialFields []string `json:"credentialFields,omitempty"`

	// Revision changes on every persisted update and is used for optimistic
	// concurrency checks.
	Revision string `json:"revision"`

	CreatedAt string `json:"createdAt,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`

	// Last runtime metadata (updated by sync runs).
	LastAttemptAt string `json:"lastAttemptAt,omitempty"`
	LastRunAt     string `json:"lastRunAt,omitempty"`
	LastStatus    string `json:"lastStatus,omitempty"`
	LastError     string `json:"lastError,omitempty"`
}

// SyncMapping maps logical directory fields onto provider fields. Empty values
// fall back to provider defaults documented in docs/design/enterprise.md.
// Providers that expose a fixed schema (the IM adapters) ignore Mapping.
type SyncMapping struct {
	DepartmentID       string `json:"departmentId,omitempty"`
	DepartmentParentID string `json:"departmentParentId,omitempty"`
	DepartmentName     string `json:"departmentName,omitempty"`
	DepartmentOrder    string `json:"departmentOrder,omitempty"`

	UserID             string `json:"userId,omitempty"`
	UserName           string `json:"userName,omitempty"`
	UserDepartments    string `json:"userDepartments,omitempty"`
	UserMainDepartment string `json:"userMainDepartment,omitempty"`
	UserPosition       string `json:"userPosition,omitempty"`
	UserLeader         string `json:"userLeader,omitempty"`
	UserActive         string `json:"userActive,omitempty"`
}

// SyncScope restricts the fetched directory before it is applied.
type SyncScope struct {
	// DepartmentIDs limits the sync to these external department ids and
	// their descendants. Empty means the whole directory returned by the
	// provider.
	DepartmentIDs []string `json:"departmentIds,omitempty"`
	// IncludeDisabled keeps disabled users from the provider in the sync
	// result as suspended members. When false they are treated as absent.
	IncludeDisabled bool `json:"includeDisabled,omitempty"`
}

// SyncSchedule controls periodic synchronization.
type SyncSchedule struct {
	// IntervalSeconds is the minimum time between scheduled attempts. 0 means
	// manual only.
	IntervalSeconds int `json:"intervalSeconds,omitempty"`
}

// SyncSourceInput is the POST/PUT request body for a sync source. Credential
// values are write-only: on update an omitted Credentials map keeps existing
// values, an empty string deletes a field and "***" keeps the existing value.
type SyncSourceInput struct {
	ID          string            `json:"id,omitempty"`
	Name        string            `json:"name,omitempty"`
	Kind        string            `json:"kind"`
	Provider    string            `json:"provider"`
	Enabled     *bool             `json:"enabled,omitempty"`
	Options     map[string]string `json:"options,omitempty"`
	Credentials map[string]string `json:"credentials,omitempty"`
	Mapping     SyncMapping       `json:"mapping"`
	Scope       SyncScope         `json:"scope"`
	Schedule    SyncSchedule      `json:"schedule"`
	// Revision is optional on update; when supplied it must match the stored
	// revision or the request is rejected with 409.
	Revision string `json:"revision,omitempty"`
}

// SyncSourceView is the redacted API representation of a sync source.
// Credential values are never returned.
type SyncSourceView struct {
	SyncSource
	CredentialsSet map[string]bool `json:"credentialsSet,omitempty"`
	LastRun        *SyncRun        `json:"lastRun,omitempty"`
}

// SyncDirectory is the normalized directory snapshot returned by a provider.
// All identifiers are strings local to the source; department ids and user
// ids are mapped into AgentTeams identifiers by the service.
type SyncDirectory struct {
	Departments []SyncDepartment
	Users       []SyncUser
}

// SyncDepartment is one provider department.
type SyncDepartment struct {
	ExternalID       string
	ParentExternalID string
	Name             string
	Order            int
}

// SyncUser is one provider user.
type SyncUser struct {
	ExternalID     string
	Name           string
	DepartmentIDs  []string
	MainDepartment string
	Position       string
	Leader         bool
	Active         bool
}

// SyncDiff is the computed delta of a sync run or preview.
type SyncDiff struct {
	DepartmentsAdded   []Department `json:"departmentsAdded"`
	DepartmentsUpdated []Department `json:"departmentsUpdated"`
	DepartmentsRemoved []Department `json:"departmentsRemoved"`
	Changes            []Change     `json:"changes"`
}

// SyncRun is one recorded (or previewed) execution of a sync source.
type SyncRun struct {
	ID         string `json:"id"`
	SourceID   string `json:"sourceId"`
	Trigger    string `json:"trigger"`
	Status     string `json:"status"`
	DryRun     bool   `json:"dryRun"`
	Actor      string `json:"actor,omitempty"`
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt,omitempty"`
	DurationMs int64  `json:"durationMs,omitempty"`

	Departments int `json:"departments"`
	Members     int `json:"members"`

	Diff  SyncDiff `json:"diff"`
	Error string   `json:"error,omitempty"`
}

// syncSecretRef returns the SecretStore reference for a sync source's
// credentials. Source ids are restricted to lowercase alphanumerics and
// hyphens so the reference survives OSSSecretStore sanitization.
func syncSecretRef(id string) string {
	return "sync-" + id
}
