package spaces

import (
	"slices"
	"testing"
)

// Include a removed member whose role cells outlived the join date.
func TestLiveMemberIDs(t *testing.T) {
	r, session := liveRepo(t, "member_ids", "CREATE TABLE space_members (space_id bigint, user_id bigint, joined_at timestamp, role_ids set<bigint>, PRIMARY KEY (space_id,user_id))")
	defer session.Close()
	for _, row := range []string{"1,1,1000,{4,5}", "1,2,null,{4}", "1,3,1000,null", "1,4,1000,{6}", "2,5,1000,{4}"} {
		if err := session.ExecStmt("INSERT INTO space_members (space_id,user_id,joined_at,role_ids) VALUES (" + row + ")"); err != nil {
			t.Fatal(err)
		}
	}
	svc := &Service{repo: r}
	ids, err := svc.ListSpaceMemberUserIDs(t.Context(), 1)
	if err != nil || !slices.Equal(ids, []int64{1, 3, 4}) {
		t.Fatalf("all IDs %v, err %v", ids, err)
	}

	for _, tc := range []struct {
		roles map[int64]struct{}
		want  []int64
	}{
		{map[int64]struct{}{4: {}, 5: {}}, []int64{1}},
		{map[int64]struct{}{6: {}}, []int64{4}},
		{map[int64]struct{}{}, nil},
	} {
		ids, err := r.ListMemberIDs(t.Context(), 1, tc.roles)
		if err != nil || !slices.Equal(ids, tc.want) {
			t.Errorf("roles %v: IDs %v, err %v", tc.roles, ids, err)
		}
	}
}
