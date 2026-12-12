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
	Status     string // pending | applying | applied | failed | rolled_back | skipped | superseded | notify
	Auto       bool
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
}

func (o Override) Empty() bool {
	return o.Policy == "" && o.AutoLevel == "" && o.Track == "" && o.TagPattern == "" && o.ReleaseRepo == ""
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
`)
	if err != nil {
		return nil, err
	}
	// Columns added after the first release: add them to older databases.
	for _, col := range []string{"track", "tag_pattern", "release_repo"} {
		_, _ = db.Exec(`ALTER TABLE overrides ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`) // "duplicate column" = already there
	}
	// Anything left "applying" was interrupted by a restart mid-update.
	_, _ = db.Exec(`UPDATE updates SET status='failed', detail='interrupted: Mr-DNA restarted during the update' WHERE status='applying'`)
	return &Store{db: db}, nil
}

const updCols = `id,key,container,image,from_tag,to_tag,from_digest,to_digest,kind,status,auto,notes,notes_url,discord_msg,detail,by,created_at,updated_at`

func scanUpdate(row interface{ Scan(...any) error }) (*Update, error) {
	u := &Update{}
	var c, up string
	err := row.Scan(&u.ID, &u.Key, &u.Container, &u.Image, &u.FromTag, &u.ToTag, &u.FromDigest, &u.ToDigest,
		&u.Kind, &u.Status, &u.Auto, &u.Notes, &u.NotesURL, &u.DiscordMsg, &u.Detail, &u.By, &c, &up)
	if err != nil {
		return nil, err
	}
	u.CreatedAt, _ = time.Parse(time.RFC3339, c)
	u.UpdatedAt, _ = time.Parse(time.RFC3339, up)
	return u, nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

func (s *Store) InsertUpdate(u *Update) error {
	t := now()
	res, err := s.db.Exec(`INSERT INTO updates(key,container,image,from_tag,to_tag,from_digest,to_digest,kind,status,auto,notes,notes_url,detail,by,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, u.Key, u.Container, u.Image, u.FromTag, u.ToTag, u.FromDigest, u.ToDigest,
		u.Kind, u.Status, u.Auto, u.Notes, u.NotesURL, u.Detail, u.By, t, t)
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

// ClaimForApply atomically moves a pending/notify/failed update to applying,
// so a double click (or Discord + web UI at once) can't run it twice.
func (s *Store) ClaimForApply(id int64, by string) (bool, error) {
	res, err := s.db.Exec(`UPDATE updates SET status='applying', by=?, detail='', updated_at=? WHERE id=? AND status IN ('pending','failed','rolled_back')`,
		by, now(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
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
	q := `SELECT ` + updCols + ` FROM updates WHERE status IN ('pending','notify','failed','rolled_back','applying')`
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

func (s *Store) IsSkipped(key, version string) bool {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM skipped WHERE key=? AND version=?`, key, version).Scan(&n)
	return n > 0
}

func (s *Store) GetOverride(key string) Override {
	o := Override{Key: key}
	err := s.db.QueryRow(`SELECT policy, auto_level, track, tag_pattern, release_repo FROM overrides WHERE key=?`, key).
		Scan(&o.Policy, &o.AutoLevel, &o.Track, &o.TagPattern, &o.ReleaseRepo)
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
	_, err := s.db.Exec(`INSERT INTO overrides(key,policy,auto_level,track,tag_pattern,release_repo) VALUES(?,?,?,?,?,?)
ON CONFLICT(key) DO UPDATE SET policy=excluded.policy, auto_level=excluded.auto_level, track=excluded.track,
  tag_pattern=excluded.tag_pattern, release_repo=excluded.release_repo`,
		o.Key, o.Policy, o.AutoLevel, o.Track, o.TagPattern, o.ReleaseRepo)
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
