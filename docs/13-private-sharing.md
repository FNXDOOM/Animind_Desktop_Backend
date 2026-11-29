# Private media server, invitations and shared libraries

This document describes the JSON contract added for invite-only enrollment, friendships,
owner-scoped collections and per-viewer playback permissions. It is additive to the existing API.

## Enrollment

`POST /api/auth/signup` accepts an optional `invitation_code`. When a code is supplied, the
account is created with `account_status: "pending"` and the response contains no `access_token`:

```json
{
  "status": "pending",
  "user": { "id": "...", "username": "friend", "account_status": "pending" },
  "message": "Account created. An administrator must approve it before you can sign in."
}
```

Without a code, signup follows the legacy path and requires `ALLOW_SIGNUP=true`. The default is
`false`; invitations are the intended enrollment path. Codes are stored only as SHA-256 digests
and support expiration, usage limits and revocation.

An administrator manages codes and account state through:

- `GET /api/admin/invitations`
- `POST /api/admin/invitations` with `{ "hint": "...", "max_uses": 1, "expires_at": "...", "auto_friend_owner": true }`
- `POST /api/admin/invitations/{id}/revoke`
- `POST /api/admin/users/{id}/approve`
- `POST /api/admin/users/{id}/status/{suspended|active|removed}`
- `POST /api/admin/owner` with `{ "user_id": "..." }`

The browser console exposes the same operations at `/admin/invitations` and on the account list.
Claiming the platform owner also moves the existing hosted catalog into a private `Hosted Library`
collection; before a claim, the legacy public catalog remains available for backward compatibility.

## Friendships

All routes require authentication and are scoped to the session's account:

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/api/me/friends/code` | Read your searchable friend code |
| `GET` | `/api/me/friends/search?q=` | Search active users by username or friend code |
| `POST` | `/api/me/friends/requests` | Send a request with `{user_id}` or `{friend_code}` |
| `GET` | `/api/me/friends/requests` | List incoming and outgoing pending requests |
| `POST` | `/api/me/friends/requests/{id}/accept` | Accept an incoming request |
| `POST` | `/api/me/friends/requests/{id}/decline` | Decline an incoming request |
| `POST` | `/api/me/friends/requests/{id}/cancel` | Cancel an outgoing request |
| `GET` | `/api/me/friends` | List accepted friends |
| `DELETE` | `/api/me/friends/{id}` | Remove a friend |
| `POST` | `/api/me/blocks/{id}` | Block a user; deletes the relationship and profile shares |
| `DELETE` | `/api/me/blocks/{id}` | Unblock; does not restore friendship |
| `GET` | `/api/me/notifications` | Notification inbox with unread count |
| `POST` | `/api/me/notifications/{id}/read` | Mark one item read |

A friendship is one canonical row per user pair. Crossed requests become an accepted friendship;
blocking in either direction denies access and removes relationship-derived grants.

## Collections and effective permissions

Owners manage views over existing shows through `/api/me/collections`: create, update, delete,
add/remove shows and set selected-friend grants. Visibility is one of `private`, `friends`,
`selected` or `approved`. The permission object returned to viewers is:

```json
{ "can_view": true, "can_browse": true, "can_stream": true, "can_download": false }
```

Streaming implies browsing, browsing implies viewing, and downloading implies streaming. The
database enforces that ordering; the policy layer normalizes any malformed grant to deny.

Viewer routes:

- `GET /api/shared/collections`
- `GET /api/shared/collections/{id}/shows?q=&genre=`
- `GET /api/shared/shows/{id}`
- `GET /api/me/profile-shares`, `PUT|DELETE /api/me/profile-shares/{userID}`

Personal favourites, watchlist, history and ratings are private until the owner explicitly
shares each category with a specific accepted friend.

## Playback

`GET /api/episodes/{id}/stream-ticket` now issues a short-lived ticket bound to the requesting
account and device session. The media endpoint rechecks collection access before serving bytes,
so revoking a grant invalidates the next range request even while an old ticket is unexpired.
HLS creation, subtitles and audio-track probes apply the same check.

Direct tickets issued before this upgrade remain unbound for compatibility, but once a platform
owner is claimed they are rejected without a live authenticated session.
