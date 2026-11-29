-- 0005: invitations, account lifecycle, friendships and owner-scoped library sharing.
--
-- The hosted catalog is private by default from this migration onward. Existing accounts stay
-- active so the owner and already-approved users are not locked out by a deploy; the owner is
-- recorded separately by an explicit administrative action. A media collection is an ordered
-- view over existing shows, never a copy of the media rows.

alter table animind_users
  add column if not exists account_status text not null default 'active'
    check (account_status in ('pending', 'active', 'suspended', 'removed')),
  add column if not exists friend_code text,
  add column if not exists approved_at timestamptz;

create unique index if not exists uq_animind_users_friend_code on animind_users(friend_code)
  where friend_code is not null;
create index if not exists idx_animind_users_status on animind_users(account_status);

-- Exactly one account may own the hosted platform. The singleton check makes a second insert
-- fail at the database even if two administrators race to claim ownership.
create table if not exists platform_owner (
  singleton      boolean primary key default true check (singleton),
  user_id        uuid not null unique references animind_users(id) on delete restrict,
  claimed_by     uuid references animind_users(id) on delete set null,
  created_at     timestamptz not null default now()
);

-- Invitation values are stored only as hashes. A redemption row is the idempotency key: one
-- account can consume one invitation once, and max_uses is enforced by the atomic redemption
-- query rather than by a read-then-write race in Go.
create table if not exists invitations (
  id                   uuid primary key default gen_random_uuid(),
  code_hash            text not null unique,
  hint                 text,
  created_by           uuid not null references animind_users(id) on delete restrict,
  expires_at           timestamptz,
  max_uses             integer not null default 1 check (max_uses > 0),
  used_count           integer not null default 0 check (used_count >= 0),
  auto_friend_owner    boolean not null default false,
  revoked_at           timestamptz,
  created_at           timestamptz not null default now(),
  updated_at           timestamptz not null default now(),
  check (used_count <= max_uses)
);

create index if not exists idx_invitations_active on invitations(revoked_at, expires_at);
create index if not exists idx_invitations_creator on invitations(created_by, created_at desc);

create table if not exists invitation_redemptions (
  id            uuid primary key default gen_random_uuid(),
  invitation_id uuid not null references invitations(id) on delete cascade,
  user_id       uuid not null references animind_users(id) on delete cascade,
  redeemed_at   timestamptz not null default now(),
  unique (invitation_id, user_id)
);

create index if not exists idx_invitation_redemptions_user on invitation_redemptions(user_id);

-- One canonical row per pair regardless of who sent the request. The expression index makes
-- crossed friend requests a single relationship rather than two conflicting rows.
create table if not exists friendships (
  id           uuid primary key default gen_random_uuid(),
  requester_id uuid not null references animind_users(id) on delete cascade,
  addressee_id uuid not null references animind_users(id) on delete cascade,
  status       text not null check (status in ('pending', 'accepted', 'declined')),
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now(),
  accepted_at  timestamptz,
  check (requester_id <> addressee_id)
);

create unique index if not exists uq_friendships_pair on friendships(
  least(requester_id::text, addressee_id::text),
  greatest(requester_id::text, addressee_id::text));
create index if not exists idx_friendships_addressee on friendships(addressee_id, status);
create index if not exists idx_friendships_requester on friendships(requester_id, status);

create table if not exists user_blocks (
  blocker_id uuid not null references animind_users(id) on delete cascade,
  blocked_id uuid not null references animind_users(id) on delete cascade,
  created_at timestamptz not null default now(),
  primary key (blocker_id, blocked_id),
  check (blocker_id <> blocked_id)
);

create table if not exists media_collections (
  id          uuid primary key default gen_random_uuid(),
  owner_id    uuid not null references animind_users(id) on delete restrict,
  name        text not null,
  description text,
  visibility  text not null default 'private'
    check (visibility in ('private', 'friends', 'selected', 'approved')),
  created_at  timestamptz not null default now(),
  updated_at  timestamptz not null default now()
);

-- Expression indexes are required for case-insensitive names; a UNIQUE table constraint cannot
-- contain expressions.
create unique index if not exists uq_media_collections_owner_name
  on media_collections(owner_id, lower(trim(name)));
create index if not exists idx_media_collections_owner on media_collections(owner_id, visibility);

create table if not exists collection_items (
  collection_id uuid not null references media_collections(id) on delete cascade,
  show_id       uuid not null references shows(id) on delete cascade,
  added_by      uuid references animind_users(id) on delete set null,
  added_at      timestamptz not null default now(),
  primary key (collection_id, show_id)
);

create index if not exists idx_collection_items_show on collection_items(show_id);

-- A grant exists only for selected-friend visibility. Friends-only and approved-user access
-- are derived from relationship and account state, so removing a friend cannot leave a stale
-- grant behind. can_stream and can_download are deliberately separate from can_browse.
create table if not exists collection_grants (
  id            uuid primary key default gen_random_uuid(),
  collection_id uuid not null references media_collections(id) on delete cascade,
  user_id       uuid not null references animind_users(id) on delete cascade,
  can_view      boolean not null default false,
  can_browse    boolean not null default false,
  can_stream    boolean not null default false,
  can_download  boolean not null default false,
  created_at    timestamptz not null default now(),
  updated_at    timestamptz not null default now(),
  unique (collection_id, user_id),
  check (not (can_stream and not can_browse)),
  check (not (can_download and not can_stream))
);

create index if not exists idx_collection_grants_user on collection_grants(user_id);

-- Personal profile data is private until the owner grants a specific viewer access.
create table if not exists profile_shares (
  owner_id          uuid not null references animind_users(id) on delete cascade,
  viewer_id         uuid not null references animind_users(id) on delete cascade,
  favorites         boolean not null default false,
  watchlist         boolean not null default false,
  history           boolean not null default false,
  ratings           boolean not null default false,
  updated_at        timestamptz not null default now(),
  primary key (owner_id, viewer_id),
  check (owner_id <> viewer_id)
);

create table if not exists notifications (
  id          uuid primary key default gen_random_uuid(),
  user_id     uuid not null references animind_users(id) on delete cascade,
  kind        text not null,
  title       text not null,
  body        text,
  actor_id    uuid references animind_users(id) on delete set null,
  resource    text,
  resource_id text,
  dedupe_key  text,
  read_at     timestamptz,
  created_at  timestamptz not null default now(),
  unique (user_id, dedupe_key)
);

create index if not exists idx_notifications_inbox on notifications(user_id, read_at, created_at desc);

create table if not exists admin_audit_log (
  id          bigserial primary key,
  actor_id    uuid not null references animind_users(id) on delete restrict,
  action      text not null,
  target_type text not null,
  target_id   text,
  detail      jsonb not null default '{}'::jsonb,
  created_at  timestamptz not null default now()
);

create index if not exists idx_admin_audit_created on admin_audit_log(created_at desc);
create index if not exists idx_admin_audit_target on admin_audit_log(target_type, target_id);
