package gitbroker

import (
	"encoding/json"
	"fmt"
)

// DevDoc is the authoritative v2 development document stored at
// teams/<team>/shared/development/<mainTaskId>.json.
type DevDoc struct {
	Version      int               `json:"version"`
	TaskID       string            `json:"taskId"`
	Repositories []RepoRecord      `json:"repositories"`
	Observations []json.RawMessage `json:"observations,omitempty"`
}

// RepoRecord binds one repository to its execution branches and publications.
type RepoRecord struct {
	Repo         string              `json:"repo"`
	Source       string              `json:"source,omitempty"`
	Base         BaseRef             `json:"base"`
	Executions   []ExecutionRecord   `json:"executions"`
	Publications []PublicationRecord `json:"publications,omitempty"`
}

// BaseRef is the resolved base branch and commit for a repository record.
type BaseRef struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

// ExecutionRecord is the authoritative state of one execution branch.
type ExecutionRecord struct {
	ExecutionID string         `json:"executionId"`
	Worker      string         `json:"worker,omitempty"`
	Branch      string         `json:"branch"`
	BaseSHA     string         `json:"baseSha"`
	HeadSHA     string         `json:"headSha"`
	State       string         `json:"state"`
	Commits     []CommitRecord `json:"commits,omitempty"`
	Dirty       bool           `json:"dirty,omitempty"`
	UpdatedAt   string         `json:"updatedAt,omitempty"`
}

// CommitRecord describes one commit created through the broker.
type CommitRecord struct {
	SHA     string `json:"sha"`
	Message string `json:"message"`
	Author  string `json:"author"`
	At      string `json:"at"`
}

// PublicationRecord is reserved for P1 publish/PR state.
type PublicationRecord struct {
	Provider string `json:"provider,omitempty"`
	PR       int    `json:"pr,omitempty"`
	URL      string `json:"url,omitempty"`
	Draft    bool   `json:"draft,omitempty"`
	Status   string `json:"status,omitempty"`
}

// ParseDevDoc parses either a v1 (legacy snapshot document) or a v2 document
// into the v2 model. Legacy repository entries are preserved under
// Observations and never promoted into authoritative fields.
func ParseDevDoc(body []byte, taskID string) (*DevDoc, error) {
	var probe struct {
		Version int               `json:"version"`
		TaskID  string            `json:"taskId"`
		Repos   []json.RawMessage `json:"repositories"`
		Obs     []json.RawMessage `json:"observations"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return nil, fmt.Errorf("%w: malformed development document", ErrInvalidInput)
	}
	if probe.TaskID != "" && probe.TaskID != taskID {
		return nil, fmt.Errorf("%w: development document task mismatch", ErrConflict)
	}
	switch probe.Version {
	case 2:
		var doc DevDoc
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, fmt.Errorf("%w: malformed v2 document", ErrInvalidInput)
		}
		if doc.Repositories == nil {
			doc.Repositories = []RepoRecord{}
		}
		return &doc, nil
	case 1:
		doc := &DevDoc{Version: 2, TaskID: taskID, Repositories: []RepoRecord{}}
		for _, raw := range probe.Repos {
			doc.Observations = append(doc.Observations, append(json.RawMessage(nil), raw...))
		}
		return doc, nil
	default:
		return nil, fmt.Errorf("%w: unexpected development document version", ErrConflict)
	}
}

// Marshal serializes the document as v2.
func (d *DevDoc) Marshal() ([]byte, error) {
	d.Version = 2
	if d.Repositories == nil {
		d.Repositories = []RepoRecord{}
	}
	return json.Marshal(d)
}

// FindExecution locates a repository/execution record.
func (d *DevDoc) FindExecution(repo, executionID string) (*RepoRecord, *ExecutionRecord) {
	for i := range d.Repositories {
		r := &d.Repositories[i]
		if repo != "" && r.Repo != repo {
			continue
		}
		for j := range r.Executions {
			e := &r.Executions[j]
			if executionID == "" || e.ExecutionID == executionID {
				return r, e
			}
		}
	}
	return nil, nil
}

// UpsertExecution inserts or replaces an execution record within a repo.
func (d *DevDoc) UpsertExecution(repo, source string, base BaseRef, rec ExecutionRecord) {
	var rr *RepoRecord
	for i := range d.Repositories {
		if d.Repositories[i].Repo == repo {
			rr = &d.Repositories[i]
			break
		}
	}
	if rr == nil {
		d.Repositories = append(d.Repositories, RepoRecord{Repo: repo})
		rr = &d.Repositories[len(d.Repositories)-1]
	}
	if source != "" {
		rr.Source = source
	}
	if base.Ref != "" || base.SHA != "" {
		rr.Base = base
	}
	for i := range rr.Executions {
		if rr.Executions[i].ExecutionID == rec.ExecutionID {
			rr.Executions[i] = rec
			return
		}
	}
	rr.Executions = append(rr.Executions, rec)
}
