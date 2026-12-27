package integration

import (
	"reflect"
	"testing"

	"github.com/githubesson/lumen/internal/playlists"
)

func TestRepeatInvitePreservesAcceptedCollaborator(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	owner, member := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	store := playlists.NewStore(pool)
	p, err := store.Create(ctx, owner, t.Name(), "", playlists.VisibilityCollaborative)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Delete(ctx, p.ID) })
	invite := func(role playlists.CollaboratorRole) {
		t.Helper()
		if err := store.InviteCollaborator(ctx, p.ID, member, role); err != nil {
			t.Fatal(err)
		}
	}
	invite(playlists.RoleViewer)
	invite(playlists.RoleEditor) // pending invitations can still change
	if err := store.AcceptInvite(ctx, p.ID, member); err != nil {
		t.Fatal(err)
	}
	before, err := store.ListCollaborators(ctx, p.ID)
	if err != nil || len(before) != 1 || before[0].AcceptedAt == nil || before[0].Role != playlists.RoleEditor {
		t.Fatalf("accepted collaborators = %+v, %v", before, err)
	}
	invite(playlists.RoleViewer)
	after, err := store.ListCollaborators(ctx, p.ID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Errorf("repeat invitation changed %+v to %+v, %v", before, after, err)
	}
	if role, err := store.EffectiveRole(ctx, p.ID, member); err != nil || role != "editor" {
		t.Errorf("role after repeat invitation = %q, %v", role, err)
	}
}
