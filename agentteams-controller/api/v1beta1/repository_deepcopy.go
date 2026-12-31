package v1beta1

import (
	"k8s.io/apimachinery/pkg/runtime"
)

// DeepCopyInto copies the receiver into out.
func (in *Repository) DeepCopyInto(out *Repository) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	in.Spec.DeepCopyInto(&out.Spec)
	out.Status = in.Status
}

// DeepCopy creates a deep copy of the receiver.
func (in *Repository) DeepCopy() *Repository {
	if in == nil {
		return nil
	}
	out := new(Repository)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *Repository) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

func (in *RepositorySpec) DeepCopyInto(out *RepositorySpec) {
	*out = *in
	out.Source = in.Source
	if in.AuthRef != nil {
		cp := *in.AuthRef
		out.AuthRef = &cp
	}
	if in.AllowedTeams != nil {
		out.AllowedTeams = make([]string, len(in.AllowedTeams))
		copy(out.AllowedTeams, in.AllowedTeams)
	}
	if in.ProtectedBranches != nil {
		out.ProtectedBranches = make([]string, len(in.ProtectedBranches))
		copy(out.ProtectedBranches, in.ProtectedBranches)
	}
	if in.WorktreeMode != nil {
		v := *in.WorktreeMode
		out.WorktreeMode = &v
	}
	if in.Sync.Mirror != nil {
		v := *in.Sync.Mirror
		out.Sync.Mirror = &v
	}
}

func (in *Repository) DeepCopySpec() RepositorySpec {
	var out RepositorySpec
	in.Spec.DeepCopyInto(&out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (in *RepositoryList) DeepCopyInto(out *RepositoryList) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	if in.Items != nil {
		out.Items = make([]Repository, len(in.Items))
		for i := range in.Items {
			in.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

// DeepCopy creates a deep copy of the receiver.
func (in *RepositoryList) DeepCopy() *RepositoryList {
	if in == nil {
		return nil
	}
	out := new(RepositoryList)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *RepositoryList) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}
