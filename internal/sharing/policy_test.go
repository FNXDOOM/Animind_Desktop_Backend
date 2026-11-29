package sharing

import "testing"

func TestCollectionPermissions(t *testing.T) {
	tests := []struct {
		name      string
		viewer    ViewerFacts
		visibility Visibility
		want      CollectionAccess
	}{
		{
			name: "owner sees everything on a private collection",
			viewer: ViewerFacts{IsOwner: true}, visibility: VisibilityPrivate,
			want: CollectionAccess{true, true, true, true},
		},
		{
			name: "anonymous sees nothing",
			viewer: ViewerFacts{}, visibility: VisibilityApproved,
			want: CollectionAccess{},
		},
		{
			name: "suspended friend loses access",
			viewer: ViewerFacts{IsFriend: true, IsActive: false}, visibility: VisibilityFriends,
			want: CollectionAccess{},
		},
		{
			name: "blocked approved user loses access",
			viewer: ViewerFacts{IsActive: true, IsBlocked: true}, visibility: VisibilityApproved,
			want: CollectionAccess{},
		},
		{
			name: "non friend cannot see friends collection",
			viewer: ViewerFacts{IsActive: true}, visibility: VisibilityFriends,
			want: CollectionAccess{},
		},
		{
			name: "friend sees friends collection",
			viewer: ViewerFacts{IsActive: true, IsFriend: true}, visibility: VisibilityFriends,
			want: CollectionAccess{true, true, true, false},
		},
		{
			name: "selected friend uses explicit grant",
			viewer: ViewerFacts{IsActive: true, IsFriend: true, Grant: CollectionGrant{CanView: true}},
			visibility: VisibilitySelected,
			want: CollectionAccess{true, false, false, false},
		},
		{
			name: "selected non friend with stale grant is denied",
			viewer: ViewerFacts{IsActive: true, Grant: CollectionGrant{CanView: true, CanBrowse: true, CanStream: true}},
			visibility: VisibilitySelected,
			want: CollectionAccess{},
		},
		{
			name: "malformed grant cannot stream without browse",
			viewer: ViewerFacts{IsActive: true, IsFriend: true, Grant: CollectionGrant{CanStream: true}},
			visibility: VisibilitySelected,
			want: CollectionAccess{true, true, true, false},
		},
		{
			name: "unknown visibility denies",
			viewer: ViewerFacts{IsActive: true, IsFriend: true}, visibility: Visibility("other"),
			want: CollectionAccess{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CollectionPermissions(tt.viewer, tt.visibility)
			if got != tt.want {
				t.Fatalf("permissions = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestProfilePermissionsNeverImplicitlyShared(t *testing.T) {
	friend := ViewerFacts{IsActive: true, IsFriend: true}
	if got := ProfilePermissions(friend, ProfileShare{}); got != (ProfileShare{}) {
		t.Fatalf("friendship alone exposed profile data: %+v", got)
	}
	share := ProfileShare{Favorites: true}
	if got := ProfilePermissions(friend, share); got != share {
		t.Fatalf("explicit share was not honored: %+v", got)
	}
	friend.IsBlocked = true
	if got := ProfilePermissions(friend, share); got != (ProfileShare{}) {
		t.Fatalf("blocked viewer still had profile access: %+v", got)
	}
}
