// Package sharing holds the authorization decisions for hosted media and personal profile
// data. It is deliberately free of HTTP and SQL: every caller supplies facts that the backend
// has already verified, and the policy answers deny by default.
package sharing

// Visibility is the owner's audience for a media collection.
type Visibility string

const (
	VisibilityPrivate  Visibility = "private"
	VisibilityFriends  Visibility = "friends"
	VisibilitySelected Visibility = "selected"
	VisibilityApproved Visibility = "approved"
)

func ValidVisibility(v Visibility) bool {
	switch v {
	case VisibilityPrivate, VisibilityFriends, VisibilitySelected, VisibilityApproved:
		return true
	default:
		return false
	}
}

// ViewerFacts are the verified relationships between one account and the collection owner.
// IsAdmin is not an access bypass: platform administration does not make private media public.
type ViewerFacts struct {
	IsOwner   bool
	IsActive  bool
	IsFriend  bool
	IsBlocked bool
	Grant     CollectionGrant
}

// CollectionGrant is the explicit permission row for selected-friend visibility.
type CollectionGrant struct {
	CanView     bool
	CanBrowse   bool
	CanStream   bool
	CanDownload bool
}

// CollectionAccess is the effective permission set. Higher actions imply the lower ones so a
// malformed grant row can never produce a stream URL for a title the viewer cannot list.
type CollectionAccess struct {
	CanView     bool `json:"can_view"`
	CanBrowse   bool `json:"can_browse"`
	CanStream   bool `json:"can_stream"`
	CanDownload bool `json:"can_download"`
}

// CollectionPermissions resolves one viewer's access to one collection.
func CollectionPermissions(viewer ViewerFacts, visibility Visibility) CollectionAccess {
	if viewer.IsOwner {
		return CollectionAccess{true, true, true, true}
	}
	// A suspension or a block in either direction wins over every grant and audience.
	if !viewer.IsActive || viewer.IsBlocked {
		return CollectionAccess{}
	}
	if !ValidVisibility(visibility) {
		return CollectionAccess{}
	}

	var base CollectionGrant
	switch visibility {
	case VisibilityFriends:
		if !viewer.IsFriend {
			return CollectionAccess{}
		}
		base = CollectionGrant{CanView: true, CanBrowse: true, CanStream: true}
	case VisibilitySelected:
		if !viewer.IsFriend {
			return CollectionAccess{}
		}
		base = viewer.Grant
	case VisibilityApproved:
		base = CollectionGrant{CanView: true, CanBrowse: true, CanStream: true}
	case VisibilityPrivate:
		return CollectionAccess{}
	}

	return normalize(base)
}

func normalize(g CollectionGrant) CollectionAccess {
	access := CollectionAccess{
		CanView:     g.CanView,
		CanBrowse:   g.CanBrowse,
		CanStream:   g.CanStream,
		CanDownload: g.CanDownload,
	}
	access.CanBrowse = access.CanBrowse || access.CanStream || access.CanDownload
	access.CanView = access.CanView || access.CanBrowse
	return access
}

// ProfileShare is the owner's decision about one viewer seeing personal account data.
type ProfileShare struct {
	Favorites bool
	Watchlist bool
	History   bool
	Ratings   bool
}

// ProfilePermissions resolves personal-data access. Friendship alone never reveals private
// history; the owner must grant each category explicitly.
func ProfilePermissions(viewer ViewerFacts, share ProfileShare) ProfileShare {
	if viewer.IsOwner {
		return ProfileShare{true, true, true, true}
	}
	if !viewer.IsActive || viewer.IsBlocked {
		return ProfileShare{}
	}
	return share
}
