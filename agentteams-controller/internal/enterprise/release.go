package enterprise

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"k8s.io/apimachinery/pkg/util/validation"
)

const keyPrefix = "atep_"

var versionName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
var workerToken = regexp.MustCompile(`^atw_[a-f0-9]{64}$`)

type release struct {
	Version     string    `json:"version"`
	Worker      string    `json:"worker,omitempty"`
	Target      string    `json:"target,omitempty"`
	Image       string    `json:"image,omitempty"`
	Fingerprint string    `json:"fingerprint"`
	Note        string    `json:"note,omitempty"`
	CreatedBy   string    `json:"createdBy"`
	CreatedAt   time.Time `json:"createdAt"`
}

type accessKey struct {
	ID      string    `json:"id"`
	Label   string    `json:"label"`
	Expires time.Time `json:"expires"`
}

type endpoint struct {
	Name          string      `json:"name"`
	Enabled       bool        `json:"enabled"`
	Active        string      `json:"active"`
	Previous      string      `json:"previous,omitempty"`
	Versions      []release   `json:"versions"`
	Keys          []accessKey `json:"keys"`
	Departments   []int64     `json:"departments"`
	MaxConcurrent int         `json:"maxConcurrent"`
	Revision      string      `json:"revision"`
}

// Only endpoint (the embedded public view) can be returned to administrators.
// API keys are hashed. Worker invocation credentials must remain recoverable
// to call Higress and are stored separately from public release metadata.
type endpointRecord struct {
	endpoint
	Hashes     map[string]string `json:"hashes"`
	WorkerKeys map[string]string `json:"workerKeys"`
	Issuer     string            `json:"issuer,omitempty"`
	Grants     map[int64]string  `json:"grants,omitempty"`
}

type change struct {
	Action        string  `json:"action"`
	Revision      string  `json:"revision"`
	Version       string  `json:"version,omitempty"`
	Worker        string  `json:"worker,omitempty"`
	WorkerKey     string  `json:"workerKey,omitempty"`
	Target        string  `json:"target,omitempty"`
	Note          string  `json:"note,omitempty"`
	KeyID         string  `json:"keyId,omitempty"`
	Label         string  `json:"label,omitempty"`
	ExpiresInDays int     `json:"expiresInDays,omitempty"`
	Departments   []int64 `json:"departments,omitempty"`
	MaxConcurrent int     `json:"maxConcurrent,omitempty"`
}

func (e *endpoint) version(name string) (release, bool) {
	for _, v := range e.Versions {
		if v.Version == name {
			return v, true
		}
	}
	return release{}, false
}

func (s *Service) departmentFor(ctx context.Context, c *auth.CallerIdentity) int64 {
	if c == nil || c.Role != auth.RoleHuman {
		return 0
	}
	h, err := s.managedHuman(ctx, c.Username)
	if err != nil || h.Status.MatrixUserID != c.MatrixUserID {
		return 0
	}
	return memberDepartment(h)
}

func (s *Service) departmentEpochs(ctx context.Context) (map[int64]string, error) {
	if s.Directory == nil {
		return nil, nil
	}
	var org organizationState
	if _, err := s.read(ctx, "directory", "wecom", &org); err != nil {
		return nil, err
	}
	if org.Issuer != s.Directory.Issuer() {
		return nil, nil
	}
	return org.DepartmentEpochs, nil
}

func (s *Service) currentGrant(e endpointRecord, dept int64, epochs map[int64]string) bool {
	return dept > 0 && s.Directory != nil && e.Issuer == s.Directory.Issuer() &&
		epochs[dept] != "" && epochs[dept] == e.Grants[dept]
}

func (s *Service) permits(e endpointRecord, dept int64, epochs map[int64]string) bool {
	return s.currentGrant(e, dept, epochs) && slices.Contains(e.Departments, dept)
}

func (s *Service) endpoints(w http.ResponseWriter, r *http.Request) {
	c := auth.CallerFromContext(r.Context())
	if c == nil || c.Role != auth.RoleAdmin && c.Role != auth.RoleHuman {
		fail(w, 403, "无权访问发布列表")
		return
	}
	list, err := s.list(r.Context(), "endpoint")
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := []endpoint{}
	dept := s.departmentFor(r.Context(), c)
	epochs, err := s.departmentEpochs(r.Context())
	if err != nil {
		writeFailure(w, err)
		return
	}
	for _, obj := range list {
		var rec endpointRecord
		if json.Unmarshal(obj.Data[documentKey], &rec) != nil || obj.Name != s.recordName("endpoint", rec.Name) {
			writeFailure(w, errStore)
			return
		}
		if c.Role == auth.RoleAdmin {
			rec.Revision = obj.ResourceVersion
			rec.Departments = slices.DeleteFunc(rec.Departments, func(id int64) bool {
				return !s.currentGrant(rec, id, epochs)
			})
			out = append(out, rec.endpoint)
		} else if rec.Enabled && s.permits(rec, dept, epochs) {
			out = append(out, endpoint{Name: rec.Name, Enabled: true, Active: rec.Active})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	send(w, out)
}

func (s *Service) gatewayOrigin() (string, error) {
	u, err := url.Parse(s.GatewayURL)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("未配置内部网关")
	}
	return u.Scheme + "://" + u.Host, nil
}

type destination struct {
	url, host, model, credential, fingerprint, healthURL string
	client                                               *http.Client
}

// Stamp what can actually be routed: a specific Worker UID + desired spec
// or an operator-declared HTTPS service and model. Changing credentials does
// not change a release. Editing a target in place requires a new version.
func (s *Service) resolve(ctx context.Context, v release, credential string) (destination, error) {
	var d destination
	switch {
	case v.Worker != "" && v.Target == "":
		worker, err := s.getWorker(ctx, v.Worker)
		if err != nil {
			return d, err
		}
		domain := worker.Annotations[v1.WorkerAPIDomain]
		if !workerToken.MatchString(credential) || !strings.HasPrefix(domain, worker.Name+".") || len(validation.IsDNS1123Subdomain(domain)) != 0 ||
			worker.Status.Phase != "Running" || worker.Spec.DesiredState() != "Running" || !worker.Spec.DesiredContainerMan() || worker.UID == "" {
			return d, errors.New("请使用运行中且已发布 API 的 Worker 和有效的 Worker API 密钥")
		}
		base, err := s.gatewayOrigin()
		if err != nil {
			return d, err
		}
		d = destination{url: base + gateway.WorkerAPIPath, host: domain, model: worker.Name, credential: credential,
			fingerprint: digest([]any{worker.UID, domain, worker.Spec})}
	case v.Target != "" && v.Worker == "":
		t, ok := s.Targets[v.Target]
		if !ok || t.Kind != "remote" || !t.valid() {
			return d, errors.New("远程 Agent 未配置或已移除")
		}
		snapshot := []string{t.Kind, t.URL, t.Model, t.HealthURL}
		if t.image != "" {
			snapshot = append(snapshot, t.image)
		}
		d = destination{url: t.URL, model: t.Model, credential: t.Token, healthURL: t.HealthURL, client: t.client,
			fingerprint: digest(snapshot)}
	default:
		return d, errors.New("请选择一个已发布的 Worker 或远程 Agent")
	}
	if v.Fingerprint != "" && v.Fingerprint != d.fingerprint {
		return destination{}, errors.New("目标配置与版本快照不一致，请新建版本")
	}
	if d.client == nil {
		d.client = s.http
	}
	return d, nil
}

// Promotion never sends a real user prompt. A Worker returns its documented
// validation error only after passing both gateway and listener authentication.
func (s *Service) ready(ctx context.Context, v release, d destination) error {
	child, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var req *http.Request
	var err error
	if v.Worker != "" {
		if s.WorkerReady == nil || s.WorkerReady(child, v.Worker, d.host) != nil {
			return errors.New("Worker 网关尚未就绪")
		}
		req, err = http.NewRequestWithContext(child, http.MethodPost, d.url, bytes.NewReader([]byte(`{}`)))
		if err == nil {
			req.Host = d.host
			req.Header.Set("Content-Type", "application/json")
		}
	} else {
		if d.healthURL == "" {
			return errors.New("请为远程 Agent 配置同源 healthUrl")
		}
		req, err = http.NewRequestWithContext(child, http.MethodGet, d.healthURL, nil)
	}
	if err != nil {
		return errors.New("无法构造健康检查")
	}
	req.Header.Set("Authorization", "Bearer "+d.credential)
	res, err := d.client.Do(req)
	if err != nil {
		return errors.New("目标健康检查连接失败")
	}
	defer res.Body.Close()
	if v.Worker != "" {
		var result struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if res.StatusCode == 400 && json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&result) == nil && result.Error.Code == "invalid_request_error" {
			return nil
		}
	} else if res.StatusCode >= 200 && res.StatusCode < 300 {
		return nil
	}
	return errors.New("目标健康检查失败，请核对上游状态和密钥")
}

func (s *Service) changeEndpoint(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !namePattern.MatchString(name) {
		fail(w, 400, "Endpoint 需以小写字母开头，仅可包含小写字母、数字和短横线，最多 48 位")
		return
	}
	var in change
	if !input(w, r, &in) {
		return
	}
	ctx := r.Context()
	var rec endpointRecord
	obj, err := s.read(ctx, "endpoint", name, &rec)
	if err != nil {
		writeFailure(w, err)
		return
	}
	if obj.ResourceVersion != in.Revision {
		writeFailure(w, errConflict)
		return
	}
	if obj.ResourceVersion == "" {
		if in.Action != "stage" {
			fail(w, 404, "Endpoint 不存在")
			return
		}
		rec = endpointRecord{endpoint: endpoint{Name: name, Keys: []accessKey{}, Departments: []int64{}, MaxConcurrent: 8}, WorkerKeys: map[string]string{}, Hashes: map[string]string{}}
	}
	if rec.Name != name || rec.Hashes == nil || rec.WorkerKeys == nil {
		writeFailure(w, errStore)
		return
	}
	detail := ""
	raw := ""
	switch in.Action {
	case "stage":
		if !versionName.MatchString(in.Version) || len(in.Note) > 500 || len(rec.Versions) >= 128 {
			fail(w, 400, "版本名或说明无效，或已达到 128 个版本上限")
			return
		}
		if _, ok := rec.version(in.Version); ok {
			fail(w, 409, "版本已存在，不可覆盖")
			return
		}
		if in.Target != "" && in.WorkerKey != "" {
			fail(w, 400, "远程目标不可提交 Worker 密钥")
			return
		}
		v := release{Version: in.Version, Worker: in.Worker, Target: in.Target, Note: in.Note, CreatedBy: auth.CallerFromContext(ctx).Username, CreatedAt: s.now()}
		d, err := s.resolve(ctx, v, in.WorkerKey)
		if err != nil {
			fail(w, 409, err.Error())
			return
		}
		v.Fingerprint = d.fingerprint
		v.Image = s.Targets[in.Target].image
		rec.Versions = append(rec.Versions, v)
		if in.Worker != "" {
			rec.WorkerKeys[v.Version] = in.WorkerKey
		}
		detail = v.Version
	case "publish", "rollback", "worker-key":
		version := in.Version
		if in.Action == "rollback" {
			version = rec.Previous
		}
		v, ok := rec.version(version)
		if !ok {
			fail(w, 409, "未找到可切换的目标版本")
			return
		}
		if in.Action == "worker-key" {
			if v.Worker == "" {
				fail(w, 400, "该版本没有 Worker 密钥")
				return
			}
			rec.WorkerKeys[version] = in.WorkerKey
		}
		d, err := s.resolve(ctx, v, rec.WorkerKeys[version])
		if err == nil {
			err = s.ready(ctx, v, d)
		}
		if err != nil {
			fail(w, 409, err.Error())
			return
		}
		if in.Action != "worker-key" {
			if rec.Active != version {
				rec.Previous, rec.Active = rec.Active, version
			}
			rec.Enabled = true
		}
		detail = version
	case "disable":
		rec.Enabled = false
	case "access":
		if in.MaxConcurrent < 1 || in.MaxConcurrent > 256 {
			fail(w, 400, "并发数应在 1 至 256 之间")
			return
		}
		rec.Grants = make(map[int64]string)
		if len(in.Departments) > 0 {
			var org organizationState
			if s.Directory == nil {
				fail(w, 409, "未配置企业微信")
				return
			}
			if _, err := s.read(ctx, "directory", "wecom", &org); err != nil {
				writeFailure(w, err)
				return
			}
			if org.Issuer != s.Directory.Issuer() || org.Incomplete {
				fail(w, 409, "请先完成企业微信组织同步")
				return
			}
			for _, id := range in.Departments {
				if org.DepartmentEpochs[id] == "" {
					fail(w, 400, "部门不存在")
					return
				}
				rec.Grants[id] = org.DepartmentEpochs[id]
			}
			rec.Issuer = org.Issuer
		}
		slices.Sort(in.Departments)
		rec.Departments = slices.Compact(in.Departments)
		rec.MaxConcurrent = in.MaxConcurrent
		detail = fmt.Sprintf("departments=%v concurrency=%d", rec.Departments, rec.MaxConcurrent)
	case "key-create":
		if strings.TrimSpace(in.Label) == "" || len(in.Label) > 100 || in.ExpiresInDays < 1 || in.ExpiresInDays > 365 {
			fail(w, 400, "请填写密钥用途和 1 至 365 天有效期")
			return
		}
		rec.Keys = slices.DeleteFunc(rec.Keys, func(k accessKey) bool {
			if !s.now().Before(k.Expires) {
				delete(rec.Hashes, k.ID)
				return true
			}
			return false
		})
		if len(rec.Keys) >= 32 {
			fail(w, 409, "请先吊销不再使用的密钥")
			return
		}
		raw = keyPrefix + randomID()
		hash := digest(raw)
		key := accessKey{ID: hash[:16], Label: in.Label, Expires: s.now().Add(time.Duration(in.ExpiresInDays) * 24 * time.Hour)}
		rec.Keys = append(rec.Keys, key)
		rec.Hashes[key.ID] = hash
		detail = key.ID
	case "key-revoke":
		if _, ok := rec.Hashes[in.KeyID]; !ok {
			fail(w, 404, "密钥不存在")
			return
		}
		delete(rec.Hashes, in.KeyID)
		rec.Keys = slices.DeleteFunc(rec.Keys, func(k accessKey) bool { return k.ID == in.KeyID })
		detail = in.KeyID
	default:
		fail(w, 400, "未知发布操作")
		return
	}
	if err = s.save(ctx, obj, rec); err != nil {
		writeFailure(w, err)
		return
	}
	s.audit(ctx, "endpoint_"+in.Action, name, detail)
	rec.Revision = obj.ResourceVersion
	send(w, struct {
		endpoint
		APIKey string `json:"apiKey,omitempty"`
	}{rec.endpoint, raw})
}
