package controller

import (
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

func TestSuspendedDirectoryHumanCannotRejoinThroughTeam(t *testing.T) {
	h := newHuman("staff", v1.HumanSpec{PermissionLevel: 2, AccessibleTeams: []string{"ops"}, AccessibleWorkers: []string{"agent"}, IdentitySource: &v1.IdentitySourceSpec{Issuer: "https://id.example", Subject: "user"}})
	h.Annotations = map[string]string{v1.HumanSuspended: "true"}
	scope := &humanScope{human: h}
	if err := newHumanRig(t).r.resolveHumanScope(scope); err != nil {
		t.Fatal(err)
	}
	h.Status.MatrixUserID = scope.identity.MatrixUserID
	h.Status.Rooms = []string{"!ops:localhost", "!agent:localhost"}
	team := newReadyTeam("ops", "!ops:localhost")
	team.Spec.HumanMembers = []v1.TeamMemberSpec{{Name: h.Name}, {MatrixUserID: h.Status.MatrixUserID}, {Name: "teammate", MatrixUserID: "@teammate:localhost"}}
	rig := newHumanRig(t, h, team, newReadyWorker("agent", "!agent:localhost"))
	rig.prov.AppServiceEnabled = true
	derived := (&TeamReconciler{Client: rig.client}).deriveTeamWithResolvedIdentities(t.Context(), team, teamAdminActor{})
	if len(derived.Spec.HumanMembers) != 1 || derived.Spec.HumanMembers[0].Name != "teammate" || len(team.Spec.HumanMembers) != 3 {
		t.Fatal("suspended member retained or source was edited")
	}
	grants, err := humanWorkerGrants(t.Context(), rig.client, "default")
	if err != nil || len(grants) > 0 {
		t.Fatal("worker allowed suspended user")
	}
	out, _, err := rig.reconcile("staff")
	if err != nil || len(out.Status.Rooms) != 0 || len(rig.prov.Calls.KickFromRoom) != 2 || len(rig.prov.Calls.InviteToRoom) != 0 || len(rig.prov.Calls.RegisterAppServiceUser) != 0 {
		t.Fatalf("suspension did not revoke existing memberships: %v, status=%+v", err, out.Status)
	}
	team.Spec.Admin = &v1.TeamAdminSpec{Name: h.Name}
	if _, err := resolveTeamAdminActor(t.Context(), rig.client, rig.prov, team); err == nil {
		t.Fatal("suspended admin still acted for team")
	}
}
