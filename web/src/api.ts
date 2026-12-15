// The daemon's JSON API (src/internal/adapter/httpapi). Every call carries
// the X-TritonDrive header the server requires on changes (CSRF defence) and
// the session cookie.

export interface User {
  name: string;
  admin: boolean;
  created: string;
  /** Linked to the identity provider: signs in there; their password is for shares only. */
  sso: boolean;
  share_password: boolean;
  /** Has an SMB password: SMB shares need one of their own. */
  smb_password?: boolean;
  /** Numeric id: the owner of their files over NFS and SFTP, and in permissions. */
  uid?: number;
  /** A service account: no password; its token opens its shares' private volumes. */
  service?: boolean;
  /** Signs in with a code from an authenticator app after the password (ADR-0058). */
  second_step?: boolean;
  /** May make buckets over S3 (ADR-0072). Administrators always may. */
  buckets?: boolean;
}

/** NextStep is a sign-in's answer when the password was right and a code
 * is still needed (ADR-0058). "setup": an administrator requires a second
 * step, which the person adds first. */
export interface NextStep {
  next: "code" | "setup";
  pending: string;
}

/** SignedIn is a finished sign-in; recovery_codes when the step was just added. */
export interface SignedIn {
  user: User;
  recovery_codes?: string[];
}

/** SecondStepSetup is what an authenticator app adds: the QR code, or the key typed in. */
export interface SecondStepSetup {
  secret: string;
  uri: string;
  /** The QR code, as a PNG data URL. */
  qr: string;
}

export interface SecondStepStatus {
  on: boolean;
  recovery_left: number;
  /** An administrator requires it: it can't be turned off. */
  required: boolean;
}

/** Who must use a second step. */
export type SecondStepRequired = "off" | "admins" | "everyone";

/** An app password, for WebDAV and SFTP (ADR-0058). */
export interface AppPassword {
  id: number;
  name: string;
  created: string;
  used?: string;
  address?: string;
}

export interface NewAppPassword extends AppPassword {
  /** Shown once. */
  password: string;
}

/** The parts of the activity log (ADR-0059). */
export type AuditArea = "sign-ins" | "users" | "shares" | "volumes" | "disks" | "storage" | "security" | "alerts";

/** What a change altered. A secret has neither value: it changed. */
export interface AuditChange {
  what: string;
  from?: string;
  to?: string;
}

/** An entry of the activity log: who changed what, and when. */
export interface AuditEntry {
  id: number;
  time: string;
  /** Who made the change; "" for TritonDrive itself. */
  by: string;
  address: string;
  /** How: web, webdav, sftp, smb, cli (the command line on the node). */
  protocol: string;
  /** The browser or app. */
  agent: string;
  area: AuditArea;
  /** A code for scripts, such as share.add. */
  action: string;
  /** A plain sentence: "Added share photos on volume family." */
  text: string;
  /** The user it is about, if any. */
  about: string;
  changes: AuditChange[];
}

/** AuditFilter picks entries of the log; since and until are times. */
export interface AuditFilter {
  by?: string;
  area?: string;
  q?: string;
  since?: string;
  until?: string;
}

export interface AuditPage {
  entries: AuditEntry[];
  /** Older entries match too: ask with before. */
  more: boolean;
}

function auditQuery(f: AuditFilter, before?: number): string {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(f)) if (v) q.set(k, v);
  if (before) q.set("before", String(before));
  const s = q.toString();
  return s ? "?" + s : "";
}

/** isNextStep tells a sign-in that needs a code from one that is done. */
export function isNextStep(r: User | NextStep): r is NextStep {
  return "next" in r && "pending" in r;
}

/** A set of users that permissions can name (ADR-0026). */
export interface Group {
  name: string;
  gid: number;
  members: string[];
  created: string;
}

/** A lock a client holds on a file, over any protocol (ADR-0030). */
export interface HeldLock {
  volume: string;
  path: string;
  file: number;
  protocol: "smb" | "nfs" | "webdav" | string;
  /** The holder's id, a 64-bit number, so a string. */
  owner: string;
  /** Who holds it, as its protocol knows them: "alice over WebDAV". */
  holder: string;
  kind: "shared" | "exclusive" | "write" | string;
  start: number;
  /** The last byte locked; -1 for the end of the file. */
  end: number;
  since: string;
  expires?: string;
  /** Administrators may release it: WebDAV's and NFS's. */
  releasable: boolean;
}

/** A user or group in permissions; name is absent for one deleted since. */
export interface IdRef {
  id: number;
  name?: string;
}

/** Who an ACL entry is for. "owner" with inherit_only is CREATOR OWNER. */
export type ACEKind = "user" | "group" | "owner" | "owning_group" | "everyone";

export interface ACE {
  type: "allow" | "deny";
  kind: ACEKind;
  id?: number;
  name?: string;
  /** A Windows / NFSv4 access mask. */
  rights: number;
  files?: boolean;
  folders?: boolean;
  one_level?: boolean;
  inherit_only?: boolean;
  inherited?: boolean;
}

export interface ACL {
  /** Inheritance from the folder above is off. */
  protected: boolean;
  entries: ACE[];
}

export interface Permissions {
  owner: IdRef | null;
  group: IdRef | null;
  /** null: no ACL; everyone the share lets in may do anything. */
  acl: ACL | null;
}

export interface PermissionsUpdate {
  owner?: string;
  group?: string;
  acl?: ACL;
  remove_acl?: boolean;
  /** For a folder: pass the ACL down to everything inside, replacing theirs. */
  replace_below?: boolean;
}

/** How people sign in to the web application. */
export interface SignIn {
  password: boolean;
  /** The identity provider's name, when sign-in goes through one. */
  sso?: string;
  admin_group?: string;
  redirect_url?: string;
}

export interface State {
  setup_needed: boolean;
  user: User | null;
  pool: boolean;
  version: string;
  sftp_port: number;
  /** 0 when NFS is off. */
  nfs_port?: number;
  /** Whether NFS clients can lock: else they mount with nolock (ADR-0030). */
  nfs_locks?: boolean;
  /** Whether SMB shares are on. */
  smb?: boolean;
  /** The port disks are served on over NVMe/TCP; 0 when it is off (ADR-0056). */
  nvme_port?: number;
  /** The S3 endpoint, where shares are buckets; absent when S3 is off (ADR-0032). */
  s3?: string;
  sign_in: SignIn;
  /** Set while TritonDrive waits to be unlocked after a restart (ADR-0049). */
  locked?: boolean;
  /** The security level in force. */
  level?: Level;
  /** Why the storage pool didn't open once unlocked; it is tried again. */
  unlock_error?: string;
}

/** Level is how TritonDrive unlocks after a restart (ADR-0049). */
export type Level = "automatic" | "network" | "admin" | "recovery";
/** Also is who else may unlock it, at the network and admin levels. */
export type Also = "services" | "users";

export interface Security {
  /** The level in force, and who else may unlock it. */
  level: Level;
  also: Also[];
  /** A level chosen but not in force yet, and why not. */
  wanted?: { level: Level; also: Also[] };
  pending?: string;
  /** env: the Docker settings choose the level, so the web app can't. */
  env: boolean;
  /** The level of the machine an imported pool came from, until an
   * administrator switches to it or keeps this one. */
  imported?: { level: Level; also: Also[] };
}

export interface Unlocked {
  locked: boolean;
  error?: string;
  /** An administrator who unlocked it is signed in too. */
  user?: User;
  /** Set when a second step's code is still needed to sign in (ADR-0058). */
  next?: "code" | "setup";
  pending?: string;
}

/** A browser someone is signed in on (ADR-0057). */
export interface SessionInfo {
  id: string;
  /** How it began: a password, the identity provider, or a sign-in link. */
  kind: "password" | "sso" | "link";
  created?: string;
  used?: string;
  expires: string;
  address: string;
  /** The browser's User-Agent: browserName names it. */
  agent: string;
  /** This browser. */
  current: boolean;
}

/** What sign-in protection refuses (ADR-0057), for administrators. */
export interface SignInProtection {
  blocked: { address: string; until: string; tries: number; name: string; protocol: string }[];
  protected: { name: string; until: string; tries: number }[];
  /** The latest sign-ins that went wrong, newest first: a wrong password, or refused before it was checked. */
  recent: { time: string; name: string; address: string; protocol: string; refused: boolean }[];
  limits: { tries: number; window_minutes: number; block_minutes: number; protect_minutes: number; place_days: number };
  /** The proxies trusted to say who requests are from, and one seen that isn't. */
  proxies: { trusted: string[]; untrusted?: string; untrusted_seen?: string };
}

/** One of a user's S3 access keys (ADR-0032): one per tool or computer.
 * Its secret is shown once, when it is made. */
export interface S3Key {
  access_key: string;
  user: string;
  name: string;
  created: string;
  last_used?: string;
}

export interface NewS3Key extends S3Key {
  secret: string;
}

export interface Field {
  key: string;
  label: string;
  kind: "text" | "secret" | "bool";
  required: boolean;
  placeholder?: string;
  help?: string;
  /** Part of the account's credentials, which can be changed (ADR-0042). */
  credential?: boolean;
}

export interface Provider {
  id: string;
  label: string;
  description: string;
  oauth: boolean;
  fields: Field[] | null;
  /** The provider reports how much an account holds; without it (S3) an account is added with a size (ADR-0014). */
  reports_size: boolean;
  /** Daily transfer limits a new account starts with (ADR-0037). */
  daily_upload?: number;
  daily_download?: number;
}

export interface Account {
  name: string;
  provider: string;
  domain: string;
  /** The most the pool may store here; 0 is all the account has free. */
  quota: number;
  in_pool: boolean;
  draining: boolean;
  /** The provider's report; total 0 when it reports no size. */
  total: number;
  used: number;
  free: number;
  /** The part of used in the provider's recycle bin (OneDrive, ADR-0053). */
  bin?: number;
  /** It reports no size and has none set: it cannot join the pool until it has one. */
  needs_size: boolean;
  checked?: string;
  error?: string;
  created: string;
  details?: Record<string, string>;
  stored: number;
  shards: number;
  healthy: boolean;
  /** The provider refused a write for lack of space, until its next usage refresh. */
  full: boolean;
  /** What else is wrong with a pool member (ADR-0041). */
  problem?: AccountProblem;
  /** The provider's daily transfer limits; 0 is none (ADR-0037). */
  daily_upload: number;
  daily_download: number;
  /** Automatic rebalancing may move data to and from the account. */
  auto_rebalance: boolean;
  /** What the account moved so far today (UTC). */
  today: Day;
  /** Pool members: space left free for the account's owner. */
  reserve: number;
  /** Pool members: the pool data rebalancing aims to leave here, and automatic rebalancing's. */
  target: number;
  auto_target: number;
  /** Set while the account takes no new data: its daily upload limit, or refusals. */
  rest?: AccountRest;
  /** Read last: it reached its daily download limit. */
  download_rest?: boolean;
}

export interface AccountRest {
  until: string;
  reason: "daily-limit" | "refusing";
}

/**
 * AccountProblem is what is wrong with a pool member (ADR-0041): the provider
 * refuses its credentials, or it fails or does not answer. Since is its first
 * failure in a row; message what the latest said.
 */
export interface AccountProblem {
  kind: "refused" | "unreachable";
  since: string;
  message: string;
}

/** Day is an account's traffic on one UTC day (ADR-0037). */
export interface Day {
  /** YYYY-MM-DD, UTC. */
  day: string;
  bytes_up: number;
  bytes_down: number;
  /** The part of the bytes TritonDrive moved on its own: repair, scrub, rebalancing, snapshots. */
  upkeep_up: number;
  upkeep_down: number;
  upload_bps: number;
  download_bps: number;
  requests: number;
  errors: number;
  throttled: number;
}

/** AccountChange changes an account's pool settings; fields left out stay. */
export interface AccountChange {
  quota?: number;
  daily_upload?: number;
  daily_download?: number;
  auto_rebalance?: boolean;
}

export interface Probe {
  total: number;
  used: number;
  free: number;
  pools: string[] | null;
}

export interface Job {
  name: string;
  running: boolean;
  started: string;
  finished?: string;
  error?: string;
}

export interface PoolStatus {
  exists: boolean;
  name?: string;
  id?: string;
  created?: string;
  /** The worst that applies: lost is worse than attention, attention than degraded. */
  health?: "healthy" | "degraded" | "attention" | "lost";
  accounts?: Account[];
  blocks: number;
  logical_bytes: number;
  stored_bytes: number;
  degraded_blocks: number;
  /** Blocks too few of whose shards are left to rebuild them (ADR-0040); lostFiles lists the files they leave unreadable. */
  lost_blocks?: number;
  repair_queue: number;
  last_light_scrub?: string;
  last_deep_scrub?: string;
  last_snapshot?: string;
  jobs?: Job[];
  packs?: PackStatus;
  space?: Space;
  /** Profiles volumes use whose new files can't be saved now: too few accounts take uploads (ADR-0065). */
  blocked?: BlockedProfile[];
  /** The pool's journal: changes reach the accounts within seconds (ADR-0066). */
  changes?: ChangesStatus;
  /** fast_saves names the volumes whose saves finish before they reach the accounts (ADR-0067). */
  fast_saves?: string[];
}

/** ChangesStatus says whether the latest changes are in the accounts yet (ADR-0066). */
export interface ChangesStatus {
  /** Changes go up as they are made; false until the first snapshot after the node starts. */
  saving: boolean;
  /** How many accounts each change goes to. */
  copies: number;
  /** When the oldest change still only on this node was made; unset when every change is in. */
  since?: string;
  last_saved?: string;
  /** Why the waiting changes have not gone up, once tried. */
  error?: string;
  /** Set while accounts refuse uploads for sending too fast: changes go at most this often, in seconds, and saves wait longer (ADR-0068). */
  slowed_to?: number;
}

/** BlockedProfile is a profile too few accounts take uploads for: writes to its volumes fail until more do (ADR-0065). */
export interface BlockedProfile {
  profile: string;
  label: string;
  needs: number;
  taking: number;
  volumes: string[];
}

/** LostFile is a file a lost block leaves unreadable (ADR-0040). */
export interface LostFile {
  volume: string;
  path: string;
}

/** Space is the pool's room for data, and what rebalancing would gain (ADR-0037). */
export interface Space {
  /** The redundancy profile the figures are for: the one holding the most data. */
  profile: string;
  /** Room for more data now, after rebalancing every account, and after automatic rebalancing; -1 is no known limit. */
  room: number;
  after: number;
  auto_after: number;
  /** Data each would move, and the UTC days that takes within the daily limits (0: none applies). */
  to_move: number;
  auto_to_move: number;
  days: number;
  auto_days: number;
  rebalance?: RebalanceRun;
}

export interface RebalanceRun {
  running: boolean;
  auto: boolean;
  started: string;
  finished?: string;
  to_move: number;
  moved: number;
  /** A run waiting for the next UTC day goes on then. */
  paused_until?: string;
  stopped?: "balanced" | "daily-limits" | "stuck" | "canceled" | "max-bytes";
  error?: string;
}

/** PackStatus is how small blocks are packed together (ADR-0022). */
export interface PackStatus {
  on: boolean;
  packs: number;
  pieces: number;
  bytes: number;
  live_bytes: number;
  /** Small blocks saved on the node's disk only, until their pack uploads. */
  waiting_blocks: number;
  waiting_bytes: number;
}

export interface Profile {
  name: string;
  label: string;
  description: string;
  needs: number;
  survives: number;
  overhead: number;
  available: boolean;
  free_data: number;
  blocks: number;
  bytes: number;
}

export interface FoundPool {
  id: string;
  name: string;
  created: string;
  updated: string;
  last_snapshot?: string;
  accounts: string[] | null;
  /** What importing it needs (ADR-0044): "held", nothing, this machine holds
   * its keys; "slots", one of its recovery keys or passphrases, of the kinds
   * unlock lists; "legacy", a pool from before key slots, the recovery key
   * downloaded then; "" when its key slots could not be read. */
  keys: "held" | "slots" | "legacy" | "";
  unlock?: ("recovery" | "passphrase")[];
}

/** KeySlot is one way into the master keys (ADR-0044): this machine's key
 * file, a recovery key, or a passphrase; and as the security level wants
 * (ADR-0049), an administrator's, service account's or user's sign-in, or
 * a Tang server. */
export interface KeySlot {
  id: string;
  kind: "node" | "recovery" | "passphrase" | "admin" | "service" | "user" | "tang";
  label?: string;
  created: string;
}

export interface KeyStatus {
  /** current is the master key wrapping new data; older ones still unwrap. */
  current: string;
  older: string[];
  /** legacy: a master key is a key file from before key slots, so a
   * recovery key downloaded then still opens everything. */
  legacy: boolean;
  slots: KeySlot[];
  /** saved: the pool's copy in the clouds has the latest change. */
  saved: boolean;
  /** rotation: the last master key rotation since TritonDrive started. */
  rotation?: KeyRotation;
}

/** KeyRotation is a master key rotation (ADR-0044): a new master key goes
 * into every slot, every file key and stored secret is wrapped again under
 * it, and the old one is retired. It runs in the background; one stopped
 * part way goes on when asked again, or when TritonDrive starts. */
export interface KeyRotation {
  running: boolean;
  stage: "saving" | "switching" | "rewrapping" | "resealing" | "snapshots" | "retiring" | "done";
  started: string;
  finished?: string;
  /** done of of: how far the stage has got, when it counts. */
  done: number;
  of: number;
  rewrapped: number;
  resealed: number;
  retired: number;
  error?: string;
}

export interface NewRecoveryKey {
  key: string;
  slot: KeySlot;
  saved: boolean;
}

/** TangServer is a Tang server that opens private volumes with no one
 * signing in (ADR-0048). */
export interface TangServer {
  id: string;
  url: string;
  /** thumbprints: the signing keys trusted, as tang-show-keys prints them. */
  thumbprints: string[];
  volumes: TangVolume[];
  added: string;
  /** checked: when TritonDrive last asked it since it started; answered:
   * when it last answered; error: why the last asking failed. */
  checked?: string;
  answered?: string;
  error?: string;
  /** untrusted: its keys changed, and none it had signed the new ones. */
  untrusted: boolean;
}

/** TangVolume is a private volume a Tang server opens: bound once its key
 * is sealed for the server, which takes the volume being open. */
export interface TangVolume {
  volume: string;
  bound: boolean;
  locked: boolean;
}

export interface TangCheck {
  url: string;
  thumbprints: string[];
}

/** AlertKind is where alerts go (ADR-0050). */
export type AlertKind = "email" | "ntfy" | "webhook";

/** AlertInput is a channel as Settings sends it: secrets left empty keep
 * the saved ones. */
export interface AlertInput {
  id?: string;
  kind: AlertKind;
  urgent_only?: boolean;
  host?: string;
  port?: number;
  security?: "starttls" | "tls" | "none";
  username?: string;
  password?: string;
  from?: string;
  to?: string[];
  server?: string;
  topic?: string;
  token?: string;
  url?: string;
  format?: "json" | "discord" | "slack";
}

/** AlertChannel is a channel as the server shows it: without its secrets,
 * and a webhook's address cut after its host. */
export interface AlertChannel extends Omit<AlertInput, "password" | "token"> {
  id: string;
  added: string;
  label: string;
  password_set?: boolean;
  token_set?: boolean;
}

/** AlertResult is how a message went to one channel. */
export interface AlertResult {
  channel: string;
  kind: AlertKind;
  label: string;
  sent?: string;
  error?: string;
  /** trying: it is tried again each minute. */
  trying?: boolean;
}

/** AlertRecord is a message sent. */
export interface AlertRecord {
  id: string;
  kind: string;
  subject?: string;
  title: string;
  text: string;
  urgent: boolean;
  fixed: boolean;
  time: string;
  test?: boolean;
  results: AlertResult[];
}

/** AlertProblem is a problem known: sent, or waiting its time. */
export interface AlertProblem {
  kind: string;
  subject?: string;
  title: string;
  urgent: boolean;
  since: string;
  sent?: string;
}

export interface Alerts {
  channels: AlertChannel[];
  problems: AlertProblem[];
  log: AlertRecord[];
}

export interface ImportReport {
  name: string;
  id: string;
  volumes: number;
  shares: number;
  users: number;
  orphans_deleted: number;
  snapshot?: string;
  /** The changes made after the snapshot that came back (ADR-0066). */
  changes?: ImportedChanges;
}

/** ImportedChanges says how far the journal brought an import past its snapshot (ADR-0066). */
export interface ImportedChanges {
  batches: number;
  /** The pool is as it was then. */
  through: string;
  /** Why later changes could not be read, if any were found. */
  stopped?: string;
  /** Records left as the snapshot had them: "metadata" (volumes and files), "system" (users and shares). */
  failed?: string[];
}

export interface Volume {
  name: string;
  profile: string;
  quota: number;
  used: number;
  free: number;
  created: string;
  snapshots: SnapshotPolicy;
  /** private: the volume has its own key (ADR-0045). */
  private?: boolean;
  /** locked: a private volume nobody has opened since the node started,
   * or that was locked; its files are refused. */
  locked?: boolean;
  /** moving: its files moving to its new protection (ADR-0052). */
  moving?: VolumeMoving;
  /** description: a note for administrators about what it holds; "" for
   * none. */
  description?: string;
  /** fast_saves: saves return once on the node's disk, before they reach
   * the accounts (ADR-0067). */
  fast_saves?: boolean;
  /** saves: how long saves waited for the accounts; left out until one
   * has since the node started. */
  saves?: SaveWaits;
}

/** SaveWaits is how long a volume's saves waited for the accounts: since
 * the node started, how many did and how many gave up; of the last
 * hundred, the average and the longest wait. */
export interface SaveWaits {
  count: number;
  failed: number;
  average_seconds: number;
  longest_seconds: number;
}

/** VolumeMoving is a volume's files moving to another protection after a
 * change (ADR-0052). done and total are bytes; total is 0 until it has
 * looked. paused says why it waits: "limits" until paused_until, when the
 * accounts' daily limits are new; "unreachable", "space" or "error" while
 * it tries again every few minutes. */
export interface VolumeMoving {
  from: string;
  to: string;
  started: string;
  done: number;
  total: number;
  paused?: "limits" | "unreachable" | "space" | "error";
  paused_until?: string;
  error?: string;
}

/** SnapshotPolicy is a volume's snapshot schedule: how many automatic
 * snapshots to keep per period, and how many days each is locked. */
export interface SnapshotPolicy {
  hourly: number;
  daily: number;
  weekly: number;
  monthly: number;
  lock_days: number;
}

export interface Snapshot {
  id: number;
  name: string;
  auto: boolean;
  created: string;
  locked_until?: string;
}

export interface SnapshotList {
  snapshots: Snapshot[];
  /** Bytes only snapshots hold; present when asked for. */
  held?: number;
}

export interface Entry {
  name: string;
  size: number;
  dir: boolean;
  mode: string;
  modified: string;
  /** A symbolic link's target (ADR-0024). */
  link?: string;
  /** The link leads to a folder, which lists through it. */
  link_dir?: boolean;
  /** The link leads nowhere in the volume. */
  link_broken?: boolean;
  /** How many names a file with hard links has (ADR-0025); absent for one. */
  names?: number;
  /** The owner's and group's names (#id for deleted ones); absent for none (ADR-0026). */
  owner?: string;
  group?: string;
  /** Has permissions of its own. */
  acl?: boolean;
}

/** What an upload does where a file of its name is (ADR-0060): fail
 * (409 exists), replace it (it goes to the trash), or keep both. */
export type Exists = "fail" | "replace" | "keep";

/** An entry of the trash (ADR-0060). */
export interface TrashItem {
  id: string;
  /** Where it was. */
  path: string;
  dir: boolean;
  size: number;
  deleted: string;
  /** Who deleted it; in a share, only if it was you. */
  by?: string;
}

/** An upload in pieces: Have of Size bytes are on the node. */
export interface UploadInfo {
  id: string;
  path: string;
  size: number;
  have: number;
}

/** An entry a search found, and the folder it is in. */
export interface Found extends Entry {
  folder: string;
}

export interface Access {
  user: string;
  writable: boolean;
}

/** NFS clients in a network may use a share; NFS has no user sign-in. */
export interface NFSAccess {
  network: string;
  writable: boolean;
  /** The user the clients act as for permissions and new files; absent for nobody. */
  user?: string;
}

export interface Share {
  name: string;
  volume: string;
  path: string;
  access: Access[];
  nfs_clients?: NFSAccess[];
  /** SMB clients cache nothing: files are edited over other protocols too. */
  smb_no_caching?: boolean;
  /** NFS clients wait while the volume is locked, rather than be refused. */
  nfs_wait?: boolean;
  /** Its users may make public links (ADR-0061). In a user's own list, also false while links are off. */
  links?: boolean;
  created: string;
  webdav: string;
  sftp?: string;
  /** smb://host/share, when SMB is on. */
  smb?: string;
  /** nfs://host:port/share, when NFS is on. */
  nfs?: string;
  /** The S3 endpoint, when S3 is on: the share is the bucket of its name. */
  s3?: string;
  /** Who made it as a bucket over S3 (ADR-0072); absent for a share made here. */
  maker?: string;
  /** Its S3 versioning (ADR-0073): absent if never turned on. */
  versioning?: "Enabled" | "Suspended";
  /** Its S3 Object Lock (ADR-0074): absent if never turned on. */
  object_lock?: ObjectLock;
  /** How many S3 lifecycle rules it has (ADR-0075): absent if none. */
  lifecycle_rules?: number;
  /** Whether it has an S3 bucket policy, and whether that lets anyone read
   * it without a key while public buckets are on (ADR-0076). */
  policy?: boolean;
  public?: boolean;
}

/** ObjectLock is a bucket's S3 Object Lock (ADR-0074): on, with how long
 * new files are locked unless they ask otherwise. No mode: they aren't. */
export interface ObjectLock {
  mode?: "GOVERNANCE" | "COMPLIANCE";
  days?: number;
  years?: number;
}

/** BucketPlace is where buckets made over S3 go (ADR-0072): a new folder
 * of the bucket's name in folder of volume. No volume: none can be made. */
export interface BucketPlace {
  volume: string;
  folder: string;
}

export interface ShareRequest {
  volume: string;
  path: string;
  access: Access[];
  nfs_clients?: NFSAccess[];
  smb_no_caching?: boolean;
  nfs_wait?: boolean;
  links?: boolean;
}

/** PublicLink is a link anyone with its address may open (ADR-0061):
 * read-only, as its maker sees the file or folder now. */
export interface PublicLink {
  id: number;
  /** Its address: for its maker only. Relative when the node's public URL is unknown. */
  url?: string;
  by: string;
  /** The share it was made in; or the volume of one an administrator made on a volume. */
  share?: string;
  volume?: string;
  /** Where the file or folder is now, in its share or volume; absent once it is gone. */
  path?: string;
  name: string;
  dir: boolean;
  password: boolean;
  /** When it stops working; absent for never. */
  expires?: string;
  created: string;
  downloads: number;
  last_used?: string;
  state: "open" | "expired" | "gone" | "off" | "unavailable";
}

/** LinkRequest makes or changes a link. Left out, a new link has no
 * password and lasts 30 days, and a changed one keeps what it had. */
export interface LinkRequest {
  share?: string;
  volume?: string;
  path?: string;
  /** A password; "" removes it. */
  password?: string;
  expires?: string;
  never?: boolean;
}

/** LinkInfo is what a link opens, as whoever opens it sees it. */
export interface LinkInfo {
  name: string;
  dir: boolean;
  entry: Entry;
}

/** CopyJob is a copy to another volume, running in the background (ADR-0062). */
export interface CopyJob {
  id: string;
  by: string;
  from: string;
  snapshot?: number;
  sources: string[];
  to: string;
  into: string;
  started: string;
  finished?: string;
  state: "running" | "done" | "cancelled" | "failed" | "stopped";
  error?: string;
  copied?: string[];
  files: number;
  bytes: number;
  total_files: number;
  total_bytes: number;
}

/** DiskMachine lets machines use a disk (ADR-0056): those with the host
 * NQN, or any when it is "", at an address in the network. */
export interface DiskMachine {
  host: string;
  network: string;
}

/** DiskUser is the machine using a disk now. */
export interface DiskUser {
  host: string;
  address: string;
  since: string;
  queues: number;
}

/** Disk is a disk machines use over NVMe/TCP (ADR-0056). */
export interface Disk {
  name: string;
  volume: string;
  size: number;
  nqn: string;
  machines: DiskMachine[];
  created: string;
  user?: DiskUser;
  /** The command that connects a Linux machine; absent when NVMe/TCP is off. */
  connect?: string;
}

export interface GoogleSettings {
  client_id: string;
  configured: boolean;
  redirect_url: string;
}

/** The Microsoft app OneDrive accounts sign in through (ADR-0053). */
export interface MicrosoftSettings {
  client_id: string;
  configured: boolean;
  redirect_url: string;
  /** When the app's client secret stops working. */
  expires?: string;
}

/** A period of one account's (or the pool's) traffic. Speeds are bytes per
 * second of data requests; latencies are seconds; 0 means no traffic. */
export interface SpeedWindow {
  seconds: number;
  download_bps: number;
  upload_bps: number;
  bytes_down: number;
  bytes_up: number;
  latency_p50: number;
  latency_p95: number;
  requests: number;
  errors: number;
  throttled: number;
}

export interface SpeedPoint {
  t: string;
  download_bps: number;
  upload_bps: number;
  bytes_down: number;
  bytes_up: number;
}

export interface SpeedTest {
  at: string;
  download_bps: number;
  upload_bps: number;
  latency: number;
  bytes: number;
  error?: string;
}

export interface AccountPerformance {
  name: string;
  provider: string;
  in_pool: boolean;
  recent: SpeedWindow;
  hour: SpeedWindow;
  history: SpeedPoint[];
  speed_test?: SpeedTest;
}

export interface Performance {
  accounts: AccountPerformance[];
  pool: { recent: SpeedWindow; hour: SpeedWindow; history: SpeedPoint[] };
  cache?: { hits: number; misses: number; hit_ratio: number; used_bytes: number; max_bytes: number; dirty_bytes: number };
}

export class ApiError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
  ) {
    super(message);
  }
}

async function request<T>(method: string, path: string, body?: unknown, raw?: BodyInit): Promise<T> {
  const headers: Record<string, string> = { "X-TritonDrive": "1" };
  let payload: BodyInit | undefined = raw;
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
    payload = JSON.stringify(body);
  }
  const resp = await fetch(path, { method, headers, body: payload, credentials: "same-origin" });
  if (resp.status === 204) {
    return undefined as T;
  }
  const text = await resp.text();
  let data: unknown = undefined;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = undefined;
    }
  }
  if (!resp.ok) {
    const p = (data ?? {}) as { error?: string; code?: string };
    throw new ApiError(resp.status, p.code ?? "error", p.error ?? `${resp.status} ${resp.statusText}`);
  }
  return data as T;
}

const enc = encodeURIComponent;

export const api = {
  state: () => request<State>("GET", "/api/state"),
  setup: (username: string, password: string) => request<User>("POST", "/api/setup", { username, password }),
  login: (username: string, password: string) => request<User | NextStep>("POST", "/api/login", { username, password }),
  /** loginCode finishes a sign-in with a code from the app, or a recovery code. */
  loginCode: (pending: string, code: string) => request<SignedIn>("POST", "/api/login/code", { pending, code }),
  /** loginSetup gives a sign-in that must add a second step what the app scans. */
  loginSetup: (pending: string) => request<SecondStepSetup>("POST", "/api/login/setup", { pending }),
  logout: () => request<void>("POST", "/api/logout"),
  /** unlock unlocks TritonDrive after a restart: with a sign-in, or a recovery key or passphrase. */
  unlock: (how: { username: string; password: string } | { secret: string }) => request<Unlocked>("POST", "/api/unlock", how),
  security: () => request<Security>("GET", "/api/security"),
  setSecurity: (level: Level, also: Also[], password?: string) => request<Security>("PUT", "/api/security", { level, also, ...proof(password) }),
  keepSecurity: () => request<void>("DELETE", "/api/security/imported"),

  providers: () => request<Provider[]>("GET", "/api/providers"),
  accounts: () => request<Account[]>("GET", "/api/accounts"),
  addAccount: (name: string, provider: string, settings: Record<string, string>, quota: number) =>
    request<Account>("POST", "/api/accounts", { name, provider, settings, quota }),
  testAccount: (provider: string, settings: Record<string, string>) =>
    request<Probe>("POST", "/api/accounts/test", { provider, settings }),
  refreshAccount: (name: string) => request<Account>("POST", `/api/accounts/${enc(name)}/refresh`),
  speedTest: (name: string) => request<SpeedTest>("POST", `/api/accounts/${enc(name)}/speedtest`),
  performance: () => request<Performance>("GET", "/api/performance"),
  updateAccount: (name: string, change: AccountChange) => request<void>("PATCH", `/api/accounts/${enc(name)}`, change),
  traffic: (name: string, days: number) => request<Day[]>("GET", `/api/accounts/${enc(name)}/traffic?days=${days}`),
  deleteAccount: (name: string) => request<void>("DELETE", `/api/accounts/${enc(name)}`),
  startGoogle: (name: string, quota: number) => request<{ url: string }>("POST", "/api/accounts/google", { name, quota }),
  /** startGoogleAgain signs a Drive account in again, for new credentials (ADR-0042). */
  startGoogleAgain: (name: string) => request<{ url: string }>("POST", `/api/accounts/${enc(name)}/google`),
  /** changeCredentials gives an account new credentials for the same storage; settings left out keep their values. */
  changeCredentials: (name: string, settings: Record<string, string>) =>
    request<Account>("PUT", `/api/accounts/${enc(name)}/credentials`, { settings }),
  google: () => request<GoogleSettings>("GET", "/api/settings/google"),
  setGoogle: (client_id: string, client_secret: string) =>
    request<void>("PUT", "/api/settings/google", { client_id, client_secret }),
  startMicrosoft: (name: string, quota: number) => request<{ url: string }>("POST", "/api/accounts/microsoft", { name, quota }),
  /** startMicrosoftAgain signs a OneDrive account in again (ADR-0053). */
  startMicrosoftAgain: (name: string) => request<{ url: string }>("POST", `/api/accounts/${enc(name)}/microsoft`),
  microsoft: () => request<MicrosoftSettings>("GET", "/api/settings/microsoft"),
  /** setMicrosoft stores the Microsoft app; expires is when its secret stops working. */
  setMicrosoft: (client_id: string, client_secret: string, expires: string) =>
    request<void>("PUT", "/api/settings/microsoft", { client_id, client_secret, expires }),

  pool: () => request<PoolStatus>("GET", "/api/pool"),
  createPool: (name: string, accounts: string[]) => request<PoolStatus>("POST", "/api/pool", { name, accounts }),
  renamePool: (name: string) => request<void>("PATCH", "/api/pool", { name }),
  addToPool: (account: string) => request<void>("POST", "/api/pool/accounts", { account }),
  drain: (name: string, draining: boolean) => request<void>("POST", `/api/pool/accounts/${enc(name)}/drain`, { draining }),
  removeFromPool: (name: string) => request<void>("DELETE", `/api/pool/accounts/${enc(name)}`),
  lostFiles: () => request<LostFile[]>("GET", "/api/pool/lost"),
  scanPools: (accounts: string[]) => request<FoundPool[]>("POST", "/api/pool/scan", { accounts }),
  /** importPool brings a pool back; secret, one of its recovery keys or passphrases, opens its key slots. */
  importPool: (pool_id: string, accounts: string[], secret?: string) =>
    request<ImportReport>("POST", "/api/pool/import", secret ? { pool_id, accounts, secret } : { pool_id, accounts }),
  scrub: (deep: boolean) => request<void>("POST", "/api/pool/scrub", { deep }),
  rebalance: () => request<void>("POST", "/api/pool/rebalance"),
  stopRebalance: () => request<void>("DELETE", "/api/pool/rebalance"),
  snapshot: () => request<void>("POST", "/api/pool/snapshot"),
  profiles: () => request<Profile[]>("GET", "/api/profiles"),

  volumes: () => request<Volume[]>("GET", "/api/volumes"),
  createVolume: (name: string, profile: string, quota: number, priv = false, description = "") =>
    request<Volume>("POST", "/api/volumes", { name, profile, quota, ...(priv ? { private: true } : {}), ...(description ? { description } : {}) }),
  openVolume: (name: string, password: string) => request<Volume>("POST", `/api/volumes/${enc(name)}/open`, { password }),
  lockVolume: (name: string) => request<Volume>("POST", `/api/volumes/${enc(name)}/lock`),
  setVolumeQuota: (name: string, quota: number) => request<void>("PATCH", `/api/volumes/${enc(name)}`, { quota }),
  setSnapshotPolicy: (name: string, snapshots: SnapshotPolicy) => request<void>("PATCH", `/api/volumes/${enc(name)}`, { snapshots }),
  setVolumeProfile: (name: string, profile: string) => request<void>("PATCH", `/api/volumes/${enc(name)}`, { profile }),
  renameVolume: (name: string, to: string) => request<void>("PATCH", `/api/volumes/${enc(name)}`, { name: to }),
  setVolumeDescription: (name: string, description: string) => request<void>("PATCH", `/api/volumes/${enc(name)}`, { description }),
  setVolumeFastSaves: (name: string, fast_saves: boolean) => request<void>("PATCH", `/api/volumes/${enc(name)}`, { fast_saves }),
  makeVolumePrivate: (name: string) => request<Volume>("POST", `/api/volumes/${enc(name)}/private`),
  deleteVolume: (name: string) => request<void>("DELETE", `/api/volumes/${enc(name)}`),
  snapshots: (volume: string, held = false) => request<SnapshotList>("GET", `/api/volumes/${enc(volume)}/snapshots${held ? "?held=true" : ""}`),
  takeSnapshot: (volume: string, name: string) => request<Snapshot>("POST", `/api/volumes/${enc(volume)}/snapshots`, { name }),
  deleteSnapshot: (volume: string, id: number) => request<void>("DELETE", `/api/volumes/${enc(volume)}/snapshots/${id}`),
  restore: (volume: string, snapshot: number, path: string, replace: boolean) =>
    request<{ path: string }>("POST", `/api/files/${enc(volume)}/restore`, { snapshot, path, replace }),

  users: () => request<User[]>("GET", "/api/users"),
  createUser: (name: string, password: string, admin: boolean) => request<User>("POST", "/api/users", { name, password, admin }),
  updateUser: (name: string, update: { password?: string; admin?: boolean; buckets?: boolean }) =>
    request<void>("PATCH", `/api/users/${enc(name)}`, update),
  deleteUser: (name: string) => request<void>("DELETE", `/api/users/${enc(name)}`),
  /** signOutUser ends every session of a user (ADR-0057). */
  signOutUser: (name: string) => request<{ signed_out: number }>("POST", `/api/users/${enc(name)}/sign-out`),
  signInProtection: () => request<SignInProtection>("GET", "/api/sign-in-protection"),
  /** unblock lets an address sign in again, or an account take sign-ins from anywhere again. */
  unblock: (what: { address: string } | { name: string }) => request<void>("POST", "/api/sign-in-protection/unblock", what),
  createServiceAccount: (name: string) => request<{ user: User; token: string }>("POST", "/api/service-accounts", { name }),
  /** The activity log (ADR-0059): a page of entries, the newest first; before is the last entry's id. */
  audit: (f: AuditFilter, before?: number) => request<AuditPage>("GET", `/api/audit${auditQuery(f, before)}`),
  /** auditCSVURL downloads every entry the filter picks, as a spreadsheet. */
  auditCSVURL: (f: AuditFilter) => `/api/audit.csv${auditQuery(f)}`,
  newServiceToken: (name: string) => request<{ token: string }>("POST", `/api/service-accounts/${enc(name)}/token`),

  groups: () => request<Group[]>("GET", "/api/groups"),
  createGroup: (name: string, members: string[]) => request<Group>("POST", "/api/groups", { name, members }),
  setGroupMembers: (name: string, members: string[]) => request<Group>("PUT", `/api/groups/${enc(name)}`, { members }),
  deleteGroup: (name: string) => request<void>("DELETE", `/api/groups/${enc(name)}`),
  locks: () => request<HeldLock[]>("GET", "/api/locks"),
  releaseLock: (l: HeldLock) => request<void>("POST", "/api/locks/release", { file: l.file, protocol: l.protocol, owner: l.owner }),
  permissions: (volume: string, path: string, snapshot?: number) =>
    request<Permissions>("GET", `/api/files/${enc(volume)}/permissions?path=${enc(path)}${snapshot ? `&snapshot=${snapshot}` : ""}`),
  setPermissions: (volume: string, path: string, update: PermissionsUpdate) =>
    request<void>("PUT", `/api/files/${enc(volume)}/permissions?path=${enc(path)}`, update),

  shares: () => request<Share[]>("GET", "/api/shares"),
  createShare: (s: ShareRequest & { name: string }) => request<Share>("POST", "/api/shares", s),
  updateShare: (name: string, s: ShareRequest) => request<Share>("PUT", `/api/shares/${enc(name)}`, s),
  userSMBPassword: (name: string) => request<{ password: string }>("POST", `/api/users/${enc(name)}/smb-password`),
  clearUserSMBPassword: (name: string) => request<void>("DELETE", `/api/users/${enc(name)}/smb-password`),
  userS3Keys: (name: string) => request<S3Key[]>("GET", `/api/users/${enc(name)}/s3-keys`),
  createUserS3Key: (name: string, keyName: string) => request<NewS3Key>("POST", `/api/users/${enc(name)}/s3-keys`, { name: keyName }),
  deleteUserS3Key: (name: string, key: string) => request<void>("DELETE", `/api/users/${enc(name)}/s3-keys/${enc(key)}`),
  deleteShare: (name: string) => request<void>("DELETE", `/api/shares/${enc(name)}`),
  liftGovernance: (name: string) => request<{ lifted: number }>("POST", `/api/shares/${enc(name)}/lift-governance`),

  disks: () => request<Disk[]>("GET", "/api/disks"),
  createDisk: (d: { name: string; volume: string; size: number; machines: DiskMachine[] }) => request<Disk>("POST", "/api/disks", d),
  updateDisk: (name: string, machines: DiskMachine[]) => request<Disk>("PUT", `/api/disks/${enc(name)}`, { machines }),
  deleteDisk: (name: string) => request<void>("DELETE", `/api/disks/${enc(name)}`),

  /** The file routes work in a place: a volume, named by a string or
   * { volume }, or one of the signed-in user's shares (ADR-0051). list and
   * downloadURL read a volume snapshot's view when given its id. */
  list: (place: Place, path: string, snapshot?: number) =>
    request<Entry[]>("GET", `${filesBase(place)}${isLink(place) ? "/files" : ""}?path=${enc(path)}${snapshot ? `&snapshot=${snapshot}` : ""}`),
  mkdir: (place: Place, path: string) => request<void>("POST", `${filesBase(place)}/mkdir`, { path }),
  move: (place: Place, from: string, to: string) => request<void>("POST", `${filesBase(place)}/move`, { from, to }),
  /** remove moves an entry to the trash (ADR-0060). */
  remove: (place: Place, path: string) => request<void>("DELETE", `${filesBase(place)}?path=${enc(path)}`),
  downloadURL: (place: Place, path: string, snapshot?: number) => `${filesBase(place)}/content?path=${enc(path)}${snapshot ? `&snapshot=${snapshot}` : ""}`,
  /** previewURL shows a file in the browser: pictures, PDFs, sound and video as what they are, the rest as text. */
  previewURL: (place: Place, path: string, snapshot?: number) => `${filesBase(place)}/content?path=${enc(path)}&inline=1${snapshot ? `&snapshot=${snapshot}` : ""}`,
  /** zipURL downloads a folder, or the named entries of it, as one zip. */
  zipURL: (place: Place, path: string, names: string[] = [], snapshot?: number) =>
    `${filesBase(place)}/zip?path=${enc(path)}${names.map((n) => `&name=${enc(n)}`).join("")}${snapshot ? `&snapshot=${snapshot}` : ""}`,
  /** thumbnailURL is a picture's thumbnail (ADR-0062); the file's time makes a changed file's new. */
  thumbnailURL: (place: Place, path: string, modified: string, snapshot?: number) =>
    `${filesBase(place)}/thumbnail?path=${enc(path)}&t=${enc(modified)}${snapshot ? `&snapshot=${snapshot}` : ""}`,
  /** copy copies a file or folder into a folder of the same place, at once (ADR-0062); a taken name gets a number. */
  copy: (place: Place, from: string, into: string, snapshot?: number) =>
    request<{ path: string }>("POST", `${filesBase(place)}/copy${snapshot ? `?snapshot=${snapshot}` : ""}`, { from, into }),
  /** copyToVolume starts copying entries of a volume into a folder of another, in the background. */
  copyToVolume: (volume: string, sources: string[], to: string, into: string, snapshot?: number) =>
    request<CopyJob>("POST", `/api/files/${enc(volume)}/copy${snapshot ? `?snapshot=${snapshot}` : ""}`, { sources, volume: to, into }),
  copies: () => request<CopyJob[]>("GET", "/api/copies"),
  cancelCopy: (id: string) => request<void>("POST", `/api/copies/${enc(id)}/cancel`),
  /** upload sends a whole file in one request; it is put in place once it is all there. */
  upload: (place: Place, path: string, file: Blob, onProgress?: (fraction: number) => void, exists: Exists = "fail") =>
    sendXHR<Entry & { path: string }>("PUT", `${filesBase(place)}/content?path=${enc(path)}&exists=${exists}`, file, onProgress),
  /** Uploads in pieces (ADR-0060): start, send pieces at the offset the node has, finish. */
  startUpload: (place: Place, path: string, size: number, exists: Exists) => request<UploadInfo>("POST", `${filesBase(place)}/uploads`, { path, size, exists }),
  uploadStatus: (place: Place, id: string) => request<UploadInfo>("GET", `${filesBase(place)}/uploads/${enc(id)}`),
  uploadPiece: (place: Place, id: string, offset: number, piece: Blob, onProgress?: (fraction: number) => void) =>
    sendXHR<UploadInfo>("PUT", `${filesBase(place)}/uploads/${enc(id)}?offset=${offset}`, piece, onProgress),
  finishUpload: (place: Place, id: string, exists: Exists) => request<Entry & { path: string }>("POST", `${filesBase(place)}/uploads/${enc(id)}/finish`, { exists }),
  cancelUpload: (place: Place, id: string) => request<void>("DELETE", `${filesBase(place)}/uploads/${enc(id)}`),
  /** search finds entries below path whose names have every word of q. */
  search: (place: Place, path: string, q: string, snapshot?: number) =>
    request<{ results: Found[]; more: boolean }>("GET", `${filesBase(place)}/search?path=${enc(path)}&q=${enc(q)}${snapshot ? `&snapshot=${snapshot}` : ""}`),
  /** The trash (ADR-0060): in a share, what was deleted from inside its folder. */
  trash: (place: Place) => request<TrashItem[]>("GET", `${filesBase(place)}/trash`),
  restoreTrashed: (place: Place, id: string) => request<{ path: string }>("POST", `${filesBase(place)}/trash/${enc(id)}/restore`),
  deleteTrashed: (place: Place, id: string) => request<void>("DELETE", `${filesBase(place)}/trash/${enc(id)}`),
  emptyTrash: (place: Place) => request<{ deleted: number; left: number }>("DELETE", `${filesBase(place)}/trash`),

  keys: () => request<KeyStatus>("GET", "/api/keys"),
  /** Key slot changes need the password again, or with an identity provider a fresh sign-in there (password undefined). */
  addRecoveryKey: (label: string, password?: string) => request<NewRecoveryKey>("POST", "/api/keys/recovery", { label, ...proof(password) }),
  addPassphrase: (label: string, passphrase: string, password?: string) =>
    request<KeySlot>("POST", "/api/keys/passphrase", { label, passphrase, ...proof(password) }),
  removeKeySlot: (id: string, password?: string) => request<void>("DELETE", `/api/keys/slots/${enc(id)}`, proof(password)),
  rotateKeys: (password?: string) => request<KeyRotation>("POST", "/api/keys/rotate", proof(password)),
  tangServers: () => request<TangServer[]>("GET", "/api/tang"),
  checkTang: (url: string) => request<TangCheck>("POST", "/api/tang/check", { url }),
  /** Tang changes need the password again, as key slot changes do. */
  addTang: (url: string, thumbprint: string, password?: string) => request<TangServer>("POST", "/api/tang", { url, thumbprint, ...proof(password) }),
  trustTang: (id: string, thumbprint: string, password?: string) =>
    request<TangServer>("POST", `/api/tang/${enc(id)}/trust`, { thumbprint, ...proof(password) }),
  removeTang: (id: string, password?: string) => request<void>("DELETE", `/api/tang/${enc(id)}`, proof(password)),
  setVolumeTang: (volume: string, servers: string[], password?: string) =>
    request<void>("PUT", `/api/volumes/${enc(volume)}/tang`, { servers, ...proof(password) }),

  alerts: () => request<Alerts>("GET", "/api/alerts"),
  addAlert: (c: AlertInput) => request<AlertChannel>("POST", "/api/alerts", c),
  changeAlert: (id: string, c: AlertInput) => request<AlertChannel>("PUT", `/api/alerts/${enc(id)}`, c),
  removeAlert: (id: string) => request<void>("DELETE", `/api/alerts/${enc(id)}`),
  testAlert: (c: AlertInput) => request<void>("POST", "/api/alerts/test", c),

  myShares: () => request<Share[]>("GET", "/api/me/shares"),
  /** Public links (ADR-0061): the signed-in user's own, and for administrators everyone's. */
  myLinks: () => request<PublicLink[]>("GET", "/api/me/links"),
  createLink: (r: LinkRequest) => request<PublicLink>("POST", "/api/me/links", r),
  changeLink: (id: number, r: LinkRequest) => request<PublicLink>("PATCH", `/api/me/links/${id}`, r),
  deleteMyLink: (id: number) => request<void>("DELETE", `/api/me/links/${id}`),
  allLinks: () => request<PublicLink[]>("GET", "/api/links"),
  deleteLink: (id: number) => request<void>("DELETE", `/api/links/${id}`),
  linksSetting: () => request<{ on: boolean }>("GET", "/api/settings/links"),
  setLinksSetting: (on: boolean) => request<{ on: boolean }>("PUT", "/api/settings/links", { on }),
  /** Where buckets made over S3 go (ADR-0072). */
  bucketPlace: () => request<BucketPlace>("GET", "/api/settings/buckets"),
  setBucketPlace: (p: BucketPlace) => request<BucketPlace>("PUT", "/api/settings/buckets", p),
  /** Whether bucket policies may let anyone read without a key (ADR-0076). */
  publicBucketsSetting: () => request<{ on: boolean }>("GET", "/api/settings/public-buckets"),
  setPublicBucketsSetting: (on: boolean) => request<{ on: boolean }>("PUT", "/api/settings/public-buckets", { on }),
  /** Opening a link, for anyone with its address: list, downloadURL, zipURL and thumbnailURL take { link: code }. */
  linkInfo: (code: string) => request<LinkInfo>("GET", `/api/l/${enc(code)}`),
  linkPassword: (code: string, password: string) => request<void>("POST", `/api/l/${enc(code)}/password`, { password }),
  /** openShare opens the locked private volume one of the user's shares is on, by the share's name. */
  openShare: (share: string, password: string) => request<void>("POST", `/api/me/files/${enc(share)}/open`, { password }),
  /** changePassword changes the signed-in user's own password; this browser stays signed in. */
  changePassword: (current: string, password: string) => request<User>("POST", "/api/me/password", { current, password }),
  /** mySessions lists where the signed-in user is signed in (ADR-0057). */
  mySessions: () => request<SessionInfo[]>("GET", "/api/me/sessions"),
  signOutSession: (id: string) => request<void>("DELETE", `/api/me/sessions/${enc(id)}`),
  signOutOthers: () => request<{ signed_out: number }>("POST", "/api/me/sessions/sign-out-others"),
  /** myActivity lists what was done by or to the signed-in user's account in the last 30 days. */
  myActivity: () => request<AuditEntry[]>("GET", "/api/me/activity"),
  sharePassword: () => request<{ password: string }>("POST", "/api/me/share-password"),
  smbPassword: () => request<{ password: string }>("POST", "/api/me/smb-password"),
  clearSMBPassword: () => request<void>("DELETE", "/api/me/smb-password"),
  myS3Keys: () => request<S3Key[]>("GET", "/api/me/s3-keys"),
  createS3Key: (name: string) => request<NewS3Key>("POST", "/api/me/s3-keys", { name }),
  deleteS3Key: (key: string) => request<void>("DELETE", `/api/me/s3-keys/${enc(key)}`),
  /** The signed-in user's second sign-in step (ADR-0058). */
  secondStep: () => request<SecondStepStatus>("GET", "/api/me/second-step"),
  startSecondStep: (password: string) => request<SecondStepSetup>("POST", "/api/me/second-step/start", { password }),
  confirmSecondStep: (code: string) => request<{ recovery_codes: string[] }>("POST", "/api/me/second-step/confirm", { code }),
  turnOffSecondStep: (password: string) => request<void>("POST", "/api/me/second-step/off", { password }),
  newRecoveryCodes: (password: string) => request<{ recovery_codes: string[] }>("POST", "/api/me/second-step/recovery-codes", { password }),
  appPasswords: () => request<AppPassword[]>("GET", "/api/me/app-passwords"),
  createAppPassword: (name: string) => request<NewAppPassword>("POST", "/api/me/app-passwords", { name }),
  deleteAppPassword: (id: number) => request<void>("DELETE", `/api/me/app-passwords/${id}`),
  /** For administrators: turn off someone's second step, and who must use one. */
  turnOffSecondStepFor: (name: string, password: string) => request<void>("POST", `/api/users/${enc(name)}/second-step/off`, { password }),
  secondStepSetting: () => request<{ required: SecondStepRequired }>("GET", "/api/settings/second-step"),
  setSecondStepSetting: (required: SecondStepRequired, password: string) =>
    request<{ required: SecondStepRequired }>("PUT", "/api/settings/second-step", { required, password }),
};

/** Place is where the file browser works (ADR-0051): a volume, for
 * administrators, or one of the signed-in user's shares. A string names a
 * volume. A public link's folder or file (ADR-0061) is one too, read-only,
 * for listing, previews, downloads and thumbnails. */
export type Place = string | { volume: string } | { share: string } | { link: string };

const isLink = (p: Place): p is { link: string } => typeof p !== "string" && "link" in p;

/** sendXHR sends a body with XMLHttpRequest, which reports upload
 * progress, and reads a JSON reply as request does. */
function sendXHR<T>(method: string, url: string, body: Blob, onProgress?: (fraction: number) => void) {
  return new Promise<T>((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open(method, url);
    xhr.setRequestHeader("X-TritonDrive", "1");
    xhr.upload.onprogress = (e) => {
      if (e.lengthComputable && onProgress) onProgress(e.loaded / e.total);
    };
    xhr.onload = () => {
      let data: { error?: string; code?: string } = {};
      try {
        data = JSON.parse(xhr.responseText);
      } catch {
        /* empty */
      }
      if (xhr.status >= 200 && xhr.status < 300) resolve(data as unknown as T);
      else reject(new ApiError(xhr.status, data.code ?? "error", data.error ?? `upload failed (${xhr.status})`));
    };
    xhr.onerror = () => reject(new ApiError(0, "network", "the upload was interrupted"));
    xhr.send(body);
  });
}

function filesBase(p: Place): string {
  if (typeof p === "string") return `/api/files/${enc(p)}`;
  if ("link" in p) return `/api/l/${enc(p.link)}`;
  return "share" in p ? `/api/me/files/${enc(p.share)}` : `/api/files/${enc(p.volume)}`;
}

function proof(password?: string): { password?: string } {
  return password === undefined ? {} : { password };
}

/** browser leaves the app for another address; tests replace go. */
export const browser = {
  go(url: string) {
    window.location.href = url;
  },
};

/** ssoURL starts a sign-in at the identity provider. With reauth the person
 * signs in again to confirm an action; page is where to come back to. */
export function ssoURL(opts: { reauth?: boolean; page?: string } = {}): string {
  const q = new URLSearchParams();
  if (opts.reauth) q.set("reauth", "1");
  if (opts.page) q.set("return", opts.page);
  const s = q.toString();
  return "/api/auth/oidc/start" + (s ? "?" + s : "");
}
