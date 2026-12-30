package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	recordLabel = "agentteams.io/enterprise-record"
	ownerLabel  = "agentteams.io/enterprise-owner"
	documentKey = "record.json"
)

var (
	errConflict = errors.New("数据已变更，请刷新后重新操作")
	errStore    = errors.New("企业数据暂时不可用")
)

func writeFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, errConflict) {
		fail(w, 409, errConflict.Error())
		return
	}
	fail(w, 503, errStore.Error())
}

func (s *Service) recordLabels(kind string) map[string]string {
	labels := s.labels()
	labels[ownerLabel] = digest(s.Controller)[:16]
	labels[recordLabel] = kind
	return labels
}

func (s *Service) recordName(kind, id string) string {
	return "at-ent-" + digest(s.Controller)[:16] + "-" + kind + "-" + id
}

// All mutable records use the uncached API reader and Kubernetes resource
// versions. Never adopt, overwrite or disclose another Controller's Secret.
func (s *Service) read(ctx context.Context, kind, id string, out any) (*corev1.Secret, error) {
	obj := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: s.recordName(kind, id), Labels: s.recordLabels(kind)}, Type: corev1.SecretTypeOpaque}
	err := s.Reader.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	if apierrors.IsNotFound(err) {
		return obj, nil
	}
	if err != nil || !s.owns(obj) || obj.Labels[ownerLabel] != digest(s.Controller)[:16] || obj.Labels[recordLabel] != kind ||
		obj.Type != corev1.SecretTypeOpaque || !obj.DeletionTimestamp.IsZero() || json.Unmarshal(obj.Data[documentKey], out) != nil {
		return nil, errStore
	}
	return obj, nil
}

func (s *Service) save(ctx context.Context, obj *corev1.Secret, data any) error {
	raw, err := json.Marshal(data)
	if err != nil || len(raw) > 950<<10 {
		return errStore
	}
	if obj.Data == nil {
		obj.Data = make(map[string][]byte)
	}
	obj.Data[documentKey] = raw
	if obj.ResourceVersion == "" {
		err = s.Client.Create(ctx, obj)
	} else {
		err = s.Client.Update(ctx, obj)
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) || apierrors.IsNotFound(err) {
		return errConflict
	}
	if err != nil {
		return errStore
	}
	return nil
}

func (s *Service) list(ctx context.Context, kind string) ([]corev1.Secret, error) {
	var list corev1.SecretList
	if err := s.Reader.List(ctx, &list, client.InNamespace(s.Namespace), client.MatchingLabels(s.recordLabels(kind))); err != nil {
		return nil, errStore
	}
	return list.Items, nil
}
