package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RepositorySourceKind enumerates the supported repository sources.
const (
	RepositorySourceRemote       = "remote"
	RepositorySourceLocalPath    = "local-path"
	RepositorySourceLocalImport  = "local-import"
	RepositorySourceInternalBare = "internal-bare"
)

// Repository is a registered Git repository the control plane may prepare
// isolated task worktrees from. Credentials are never stored inline: AuthRef
// only names an existing credential/secret managed elsewhere.
type Repository struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RepositorySpec   `json:"spec,omitempty"`
	Status RepositoryStatus `json:"status,omitempty"`
}

// RepositorySpec describes where a repository comes from and how it may be used.
type RepositorySpec struct {
	Source RepositorySource `json:"source"`

	DefaultBranch     string             `json:"defaultBranch,omitempty"`
	AuthRef           *RepositoryAuthRef `json:"authRef,omitempty"`
	AllowedTeams      []string           `json:"allowedTeams,omitempty"`
	ProtectedBranches []string           `json:"protectedBranches,omitempty"`
	WorktreeMode      *bool              `json:"worktreeMode,omitempty"`
	Sync              RepositorySyncSpec `json:"sync,omitempty"`
	Limits            RepositoryLimits   `json:"limits,omitempty"`
}

// RepositorySource identifies the origin of the repository. Only the fields
// relevant to Kind are used: URL for remote, Path for local-path and for the
// bundle path of local-import.
type RepositorySource struct {
	Kind string `json:"kind"`
	URL  string `json:"url,omitempty"`
	Path string `json:"path,omitempty"`
}

// RepositoryAuthRef references a credential by name; it never contains secrets.
type RepositoryAuthRef struct {
	Kind string `json:"kind"` // credential | secret
	Name string `json:"name"`
}

// RepositorySyncSpec controls mirror maintenance.
type RepositorySyncSpec struct {
	Mirror *bool `json:"mirror,omitempty"`
	LFS    bool  `json:"lfs,omitempty"`
}

// RepositoryLimits bounds local mirror / working copy size and diff output.
type RepositoryLimits struct {
	MaxMirrorBytes int64 `json:"maxMirrorBytes,omitempty"`
	MaxRepoBytes   int64 `json:"maxRepoBytes,omitempty"`
	MaxDiffBytes   int64 `json:"maxDiffBytes,omitempty"`
}

// RepositoryStatus is the last observed reachability state written by the API.
type RepositoryStatus struct {
	Reachable         bool   `json:"reachable,omitempty"`
	DefaultBranchHead string `json:"defaultBranchHead,omitempty"`
	LastFetchAt       string `json:"lastFetchAt,omitempty"`
	Message           string `json:"message,omitempty"`
}

// RepositoryList is the list type for the Repository CRD.
type RepositoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Repository `json:"items"`
}
