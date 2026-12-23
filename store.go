package main

import (
	"database/sql"
	"errors"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

type Update struct {
	ID         int64
	Key        string // compose "project/service" or container name
	Container  string
	Image      string // configured image string before the update
	FromTag    string
	ToTag      string
	FromDigest string
	ToDigest   string
	Kind       string // digest | patch | minor | major
	Status     string // pending | approved | applying | applied | failed | rolled_back | skipped | superseded | notify
	Auto       bool
	Security   bool // the release notes mention a security fix (MRDNA_SECURITY_LANE)
	// Supply chain: the cooldown clock starts when ToDigest was released (its
	// image's build time, never later than FirstSeen), or with
	// MRDNA_COOLDOWN_FROM=seen when Mr-DNA first saw it. ToDigest is what
	// gets deployed.
	FirstSeen      time.Time
	ReleasedAt     time.Time // image config "created"; zero = not read yet
	ApprovedBy     string
	ApprovedAt     time.Time
	Override       bool   // applied before its cooldown ended
	DeployedDigest string // digest verified on the running container

	ReadyAt    time.Time // computed (not stored): release (or first seen) + the container's cooldown
	Notes      string
	NotesURL   string
	DiscordMsg string
	Detail     string
	By         string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Version identity used for "skip this version".
func (u *Update) VersionKey() string {
	if u.Kind == "digest" {
		return u.ToTag + "@" + u.ToDigest
	}
	return u.ToTag
}

func (u *Update) Label() string {
	if u.Kind == "digest" {
		return u.FromTag + " (new build " + shortDigest(u.ToDigest) + ")"
	}
	if u.Kind == KindFile {
		return u.FromTag + " → " + u.ToTag + " (compose file)"
	}
	return u.FromTag + " → " + u.ToTag
}

func shortDigest(d string) string {
	if len(d) > 19 {
		return d[7:19]
	}
	return d
}

// Override is per-container settings saved from the web UI. Every field ""
// means "use the container's label (or the default)".
type Override struct {
	Key         string
	Policy      string
	AutoLevel   string
	Track       string
	TagPattern  string
	ReleaseRepo string
	Cooldown    string // e.g. "7d", "36h", "0"
}

func (o Override) Empty() bool {
	return o.Policy == "" && o.AutoLevel == "" && o.Track == "" && o.TagPattern == "" && o.ReleaseRepo == "" && o.Cooldown == ""
}

type Event struct {
	At    time.Time
	Key   string
	Level string // info | ok | warn | error
	Msg   string
}

func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS updates(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  key TEXT NOT NULL, container TEXT NOT NULL, image TEXT NOT NULL,
  from_tag TEXT NOT NULL, to_tag TEXT NOT NULL, from_digest TEXT NOT NULL DEFAULT '', to_digest TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL, status TEXT NOT NULL, auto INTEGER NOT NULL DEFAULT 0,
  notes TEXT NOT NULL DEFAULT '', notes_url TEXT NOT NULL DEFAULT '',
  discord_msg TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '', by TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS updates_key ON updates(key, status);
CREATE TABLE IF NOT EXISTS overrides(key TEXT PRIMARY KEY, policy TEXT NOT NULL DEFAULT '', auto_level TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS skipped(key TEXT NOT NULL, version TEXT NOT NULL, at TEXT NOT NULL, PRIMARY KEY(key, version));
CREATE TABLE IF NOT EXISTS events(id INTEGER PRIMARY KEY AUTOINCREMENT, at TEXT NOT NULL, key TEXT NOT NULL, level TEXT NOT NULL, msg TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS builds(image TEXT NOT NULL, digest TEXT NOT NULL, released_at TEXT NOT NULL DEFAULT '',
  first_seen TEXT NOT NULL, gone INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(image, digest));
`)
	if err != nil {
		return nil, err
	}
	// Columns added after the first release: add them to older databases
	// ("duplicate column" errors just mean they're already there).
	for _, col := range []string{"track", "tag_pattern", "release_repo", "cooldown"} {
		_, _ = db.Exec(`ALTER TABLE overrides ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`)
	}
	for _, col := range []string{"first_seen TEXT NOT NULL DEFAULT ''", "approved_by TEXT NOT NULL DEFAULT ''",
		"approved_at TEXT NOT NULL DEFAULT ''", "override INTEGER NOT NULL DEFAULT 0", "deployed_digest TEXT NOT NULL DEFAULT ''",
		"released_at TEXT NOT NULL DEFAULT ''", "security INTEGER NOT NULL DEFAULT 0"} {
		_, _ = db.Exec(`ALTER TABLE updates ADD COLUMN ` + col)
	}
	_, _ = db.Exec(`UPDATE updates SET first_seen=created_at WHERE first_seen=''`)
	// Anything left "applying" was interrupted by a restart mid-update.
	// Self-updates are the exception: a helper container finishes those and
	// the new Mr-DNA reads its result (selfupdate.go).
	_, _ = db.Exec(`UPDATE updates SET status='failed', detail='interrupted: Mr-DNA restarted during the update' WHERE status='applying' AND detail NOT LIKE ?`, selfUpdateMark+"%")
	return &Store{db: db}, nil
}

const updCols = `id,key,container,image,from_tag,to_tag,from_digest,to_digest,kind,status,auto,notes,notes_url,discord_msg,detail,by,created_at,updated_at,
first_seen,approved_by,approved_at,override,deployed_digest,released_at,security`

func scanUpdate(row interface{ Scan(...any) error }) (*Update, error) {
	u := &Update{}
	var c, up, fs, aa, ra string
	err := row.Scan(&u.ID, &u.Key, &u.Container, &u.Image, &u.FromTag, &u.ToTag, &u.FromDigest, &u.ToDigest,
		&u.Kind, &u.Status, &u.Auto, &u.Notes, &u.NotesURL, &u.DiscordMsg, &u.Detail, &u.By, &c, &up,
		&fs, &u.ApprovedBy, &aa, &u.Override, &u.DeployedDigest, &ra, &u.Security)
	if err != nil {
		return nil, err
	}
	u.CreatedAt, _ = time.Parse(time.RFC3339, c)
	u.UpdatedAt, _ = time.Parse(time.RFC3339, up)
	u.FirstSeen, _ = time.Parse(time.RFC3339, fs)
	u.ApprovedAt, _ = time.Parse(time.RFC3339, aa)
	u.ReleasedAt, _ = time.Parse(time.RFC3339, ra)
	return u, nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// fmtTime stores a zero time as "" (not read yet).
func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// SetReleased records when u's image was built (see Update.ReleasedAt).
func (s *Store) SetReleased(id int64, at time.Time) error {
	_, err := s.db.Exec(`UPDATE updates SET released_at=? WHERE id=?`, fmtTime(at), id)
	return err
}

func (s *Store) InsertUpdate(u *Update) error {
	t := now()
	if u.FirstSeen.IsZero() {
		u.FirstSeen = time.Now().UTC()
	}
	res, err := s.db.Exec(`INSERT INTO updates(key,container,image,from_tag,to_tag,from_digest,to_digest,kind,status,auto,notes,notes_url,detail,by,created_at,updated_at,first_seen,released_at,security)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, u.Key, u.Container, u.Image, u.FromTag, u.ToTag, u.FromDigest, u.ToDigest,
		u.Kind, u.Status, u.Auto, u.Notes, u.NotesURL, u.Detail, u.By, t, t, u.FirstSeen.Format(time.RFC3339), fmtTime(u.ReleasedAt), u.Security)
	if err != nil {
		return err
	}
	u.ID, _ = res.LastInsertId()
	return nil
}

func (s *Store) SetStatus(id int64, status, detail, by string) error {
	_, err := s.db.Exec(`UPDATE updates SET status=?, detail=?, by=CASE WHEN ?='' THEN by ELSE ? END, updated_at=? WHERE id=?`,
		status, detail, by, by, now(), id)
	return err
}

func (s *Store) SetDiscordMsg(id int64, msg string) error {
	_, err := s.db.Exec(`UPDATE updates SET discord_msg=? WHERE id=?`, msg, id)
	return err
}

// ClaimForApply atomically moves an update to applying, so a double click (or
// Discord + web UI at once) can't run it twice. override = before cooldown.
func (s *Store) ClaimForApply(id int64, by string, override bool) (bool, error) {
	res, err := s.db.Exec(`UPDATE updates SET status='applying', by=?, detail='', updated_at=?,
  approved_by=CASE WHEN approved_by='' THEN ? ELSE approved_by END,
  approved_at=CASE WHEN approved_at='' THEN ? ELSE approved_at END,
  override=?
WHERE id=? AND status IN ('pending','approved','notify','failed','rolled_back')`,
		by, now(), by, now(), override, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// MarkApproved queues an update to apply once its cooldown ends.
func (s *Store) MarkApproved(id int64, by string) (bool, error) {
	res, err := s.db.Exec(`UPDATE updates SET status='approved', approved_by=?, approved_at=?, by=?, detail='', updated_at=?
WHERE id=? AND status IN ('pending','notify','failed','rolled_back')`, by, now(), by, now(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) SetDeployedDigest(id int64, digest string) error {
	_, err := s.db.Exec(`UPDATE updates SET deployed_digest=? WHERE id=?`, digest, id)
	return err
}

// PinDigest records the digest a (legacy) row will deploy, keeping its clock.
func (s *Store) PinDigest(id int64, digest string) error {
	_, err := s.db.Exec(`UPDATE updates SET to_digest=? WHERE id=?`, digest, id)
	return err
}

// DueUpdates returns rows waiting to be applied by themselves once their
// cooldown is over: approved ones, and pending auto-updates.
func (s *Store) DueUpdates() ([]*Update, error) {
	rows, err := s.db.Query(`SELECT ` + updCols + ` FROM updates WHERE status='approved' OR (status='pending' AND auto=1) ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Update
	for rows.Next() {
		u, err := scanUpdate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// FindOpenByTag returns an open row for key moving image -> toTag, whatever
// its digest (used to notice a tag being re-pushed during its cooldown).
func (s *Store) FindOpenByTag(key, image, toTag string) (*Update, error) {
	return scanUpdate(s.db.QueryRow(`SELECT `+updCols+` FROM updates WHERE key=? AND image=? AND to_tag=?
AND status IN ('pending','approved','notify','failed','rolled_back','blocked') AND kind!='digest' ORDER BY id DESC LIMIT 1`, key, image, toTag))
}

func (s *Store) GetUpdate(id int64) (*Update, error) {
	return scanUpdate(s.db.QueryRow(`SELECT `+updCols+` FROM updates WHERE id=?`, id))
}

// FindUpdate returns the newest row for key moving image -> toTag/toDigest
// whose status is one of statuses.
func (s *Store) FindUpdate(key, image, toTag, toDigest string, statuses ...string) (*Update, error) {
	rows, err := s.db.Query(`SELECT `+updCols+` FROM updates WHERE key=? AND image=? AND to_tag=? AND to_digest=? ORDER BY id DESC`, key, image, toTag, toDigest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		u, err := scanUpdate(rows)
		if err != nil {
			return nil, err
		}
		for _, st := range statuses {
			if u.Status == st {
				return u, nil
			}
		}
	}
	return nil, sql.ErrNoRows
}

// OpenUpdates returns pending/notify/failed rows, newest first. key "" = all.
func (s *Store) OpenUpdates(key string) ([]*Update, error) {
	q := `SELECT ` + updCols + ` FROM updates WHERE status IN ('pending','approved','notify','failed','rolled_back','applying','blocked')`
	args := []any{}
	if key != "" {
		q += ` AND key=?`
		args = append(args, key)
	}
	rows, err := s.db.Query(q+` ORDER BY id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Update
	for rows.Next() {
		u, err := scanUpdate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) RecentUpdates(limit int) ([]*Update, error) {
	rows, err := s.db.Query(`SELECT `+updCols+` FROM updates ORDER BY updated_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Update
	for rows.Next() {
		u, err := scanUpdate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) Skip(key, version string) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO skipped(key,version,at) VALUES(?,?,?)`, key, version, now())
	return err
}

// ---- builds of floating tags (builds.go) ----

// Build returns the recorded build digest of image (a tagged reference).
func (s *Store) Build(image, digest string) (*TagBuild, error) {
	var ra, fs string
	err := s.db.QueryRow(`SELECT released_at, first_seen FROM builds WHERE image=? AND digest=?`, image, digest).Scan(&ra, &fs)
	if err != nil {
		return nil, err
	}
	b := &TagBuild{Digest: digest}
	b.ReleasedAt, _ = time.Parse(time.RFC3339, ra)
	b.FirstSeen, _ = time.Parse(time.RFC3339, fs)
	return b, nil
}

// AddBuild records a build the first time it's seen (later calls keep the first).
func (s *Store) AddBuild(image string, b TagBuild) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO builds(image, digest, released_at, first_seen) VALUES(?,?,?,?)`,
		image, b.Digest, fmtTime(b.ReleasedAt), b.FirstSeen.UTC().Format(time.RFC3339))
	return err
}

// Builds lists the builds of image still in the registry, oldest first.
func (s *Store) Builds(image string) ([]TagBuild, error) {
	rows, err := s.db.Query(`SELECT digest, released_at, first_seen FROM builds WHERE image=? AND gone=0 ORDER BY first_seen`, image)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TagBuild
	for rows.Next() {
		var b TagBuild
		var ra, fs string
		if err := rows.Scan(&b.Digest, &ra, &fs); err != nil {
			return nil, err
		}
		b.ReleasedAt, _ = time.Parse(time.RFC3339, ra)
		b.FirstSeen, _ = time.Parse(time.RFC3339, fs)
		out = append(out, b)
	}
	return out, rows.Err()
}

// BuildGone marks a build the registry no longer has.
func (s *Store) BuildGone(image, digest string) error {
	_, err := s.db.Exec(`UPDATE builds SET gone=1 WHERE image=? AND digest=?`, image, digest)
	return err
}

// PruneBuilds forgets builds first seen before t.
func (s *Store) PruneBuilds(t time.Time) {
	_, _ = s.db.Exec(`DELETE FROM builds WHERE first_seen < ?`, t.UTC().Format(time.RFC3339))
}

func (s *Store) IsSkipped(key, version string) bool {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM skipped WHERE key=? AND version=?`, key, version).Scan(&n)
	return n > 0
}

func (s *Store) GetOverride(key string) Override {
	o := Override{Key: key}
	err := s.db.QueryRow(`SELECT policy, auto_level, track, tag_pattern, release_repo, cooldown FROM overrides WHERE key=?`, key).
		Scan(&o.Policy, &o.AutoLevel, &o.Track, &o.TagPattern, &o.ReleaseRepo, &o.Cooldown)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Override{Key: key}
	}
	return o
}

func (s *Store) SetOverride(o Override) error {
	if o.Empty() {
		_, err := s.db.Exec(`DELETE FROM overrides WHERE key=?`, o.Key)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO overrides(key,policy,auto_level,track,tag_pattern,release_repo,cooldown) VALUES(?,?,?,?,?,?,?)
ON CONFLICT(key) DO UPDATE SET policy=excluded.policy, auto_level=excluded.auto_level, track=excluded.track,
  tag_pattern=excluded.tag_pattern, release_repo=excluded.release_repo, cooldown=excluded.cooldown`,
		o.Key, o.Policy, o.AutoLevel, o.Track, o.TagPattern, o.ReleaseRepo, o.Cooldown)
	return err
}

func (s *Store) AddEvent(key, level, msg string) {
	_, _ = s.db.Exec(`INSERT INTO events(at,key,level,msg) VALUES(?,?,?,?)`, now(), key, level, msg)
	_, _ = s.db.Exec(`DELETE FROM events WHERE id <= (SELECT MAX(id) - 2000 FROM events)`)
}

func (s *Store) RecentEvents(limit int) ([]Event, error) {
	rows, err := s.db.Query(`SELECT at,key,level,msg FROM events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var at string
		if err := rows.Scan(&at, &e.Key, &e.Level, &e.Msg); err != nil {
			return nil, err
		}
		e.At, _ = time.Parse(time.RFC3339, at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---- settings file (survives losing the database) ----

type SkippedVersion struct {
	Key     string `json:"key"`
	Version string `json:"version"`
	At      string `json:"at"`
}

type SettingsFile struct {
	Note      string           `json:"_note"`
	Host      string           `json:"host"`
	Saved     string           `json:"saved"`
	Overrides []Override       `json:"overrides"`
	Skipped   []SkippedVersion `json:"skipped"`
}

func (s *Store) ExportSettings(host string) (*SettingsFile, error) {
	f := &SettingsFile{Note: "Mr-DNA per-container settings and skipped versions. Re-imported automatically if the database is empty.",
		Host: host, Saved: now(), Overrides: []Override{}, Skipped: []SkippedVersion{}}
	rows, err := s.db.Query(`SELECT key, policy, auto_level, track, tag_pattern, release_repo, cooldown FROM overrides ORDER BY key`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var o Override
		if err := rows.Scan(&o.Key, &o.Policy, &o.AutoLevel, &o.Track, &o.TagPattern, &o.ReleaseRepo, &o.Cooldown); err != nil {
			rows.Close()
			return nil, err
		}
		f.Overrides = append(f.Overrides, o)
	}
	rows.Close()
	rows, err = s.db.Query(`SELECT key, version, at FROM skipped ORDER BY key, version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k SkippedVersion
		if err := rows.Scan(&k.Key, &k.Version, &k.At); err != nil {
			return nil, err
		}
		f.Skipped = append(f.Skipped, k)
	}
	return f, rows.Err()
}

// SettingsEmpty is true for a fresh database (nothing saved, nothing skipped).
func (s *Store) SettingsEmpty() bool {
	var n int
	_ = s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM overrides) + (SELECT COUNT(*) FROM skipped)`).Scan(&n)
	return n == 0
}

func (s *Store) ImportSettings(f *SettingsFile) error {
	for _, o := range f.Overrides {
		if o.Key == "" {
			continue
		}
		if err := s.SetOverride(o); err != nil {
			return err
		}
	}
	for _, k := range f.Skipped {
		at := k.At
		if at == "" {
			at = now()
		}
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO skipped(key,version,at) VALUES(?,?,?)`, k.Key, k.Version, at); err != nil {
			return err
		}
	}
	return nil
}
