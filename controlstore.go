package main

// Mr-DNA Control's own database: the hosts (with a hash of each host's
// token and its latest report), the queue of actions you've clicked, and a
// log. Control has no Docker socket and never connects to a host.

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

const (
	actionResendAfter = 2 * time.Minute // a sent action with no result is sent again (the answer got lost)
	actionExpireAfter = time.Hour       // ...and given up on after this
)

var hostNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

type CStore struct{ db *sql.DB }

type Host struct {
	Name      string
	CreatedAt time.Time
	CreatedBy string
	LastSeen  time.Time
	LastIP    string
	Version   string
	ReportAt  time.Time
	Report    *Report // nil until the first check-in
}

// Online: checked in recently. An agent checks in again as soon as each
// long-poll ends, so this is a few seconds of slack over controlWait.
func (h *Host) Online() bool {
	return !h.LastSeen.IsZero() && time.Since(h.LastSeen) < controlWait+45*time.Second
}

type QAction struct {
	ID        int64
	Host      string
	Kind      string
	UpdateID  int64
	Label     string
	By        string
	Status    string // queued | sent | done | failed | expired
	Result    string
	CreatedAt time.Time
	DoneAt    time.Time
}

func OpenCStore(path string) (*CStore, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS hosts(name TEXT PRIMARY KEY, token_hash TEXT NOT NULL UNIQUE,
  created_at TEXT NOT NULL, created_by TEXT NOT NULL DEFAULT '', last_seen TEXT NOT NULL DEFAULT '',
  last_ip TEXT NOT NULL DEFAULT '', version TEXT NOT NULL DEFAULT '', report TEXT NOT NULL DEFAULT '', report_at TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS actions(id INTEGER PRIMARY KEY AUTOINCREMENT, host TEXT NOT NULL, kind TEXT NOT NULL,
  update_id INTEGER NOT NULL DEFAULT 0, label TEXT NOT NULL DEFAULT '', by TEXT NOT NULL, status TEXT NOT NULL,
  result TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, sent_at TEXT NOT NULL DEFAULT '', done_at TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS actions_host ON actions(host, status);
CREATE TABLE IF NOT EXISTS events(id INTEGER PRIMARY KEY AUTOINCREMENT, at TEXT NOT NULL, key TEXT NOT NULL, level TEXT NOT NULL, msg TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS discord_msgs(host TEXT NOT NULL, update_id INTEGER NOT NULL, msg_id TEXT NOT NULL,
  sig TEXT NOT NULL DEFAULT '', final INTEGER NOT NULL DEFAULT 0, at TEXT NOT NULL, PRIMARY KEY(host, update_id));
CREATE TABLE IF NOT EXISTS discord_seen(host TEXT PRIMARY KEY, events_at TEXT NOT NULL);
`)
	if err != nil {
		return nil, err
	}
	// Finished messages are never edited again: forget them after a while.
	_, _ = db.Exec(`DELETE FROM discord_msgs WHERE final=1 AND at < ?`, time.Now().Add(-90*24*time.Hour).UTC().Format(time.RFC3339))
	return &CStore{db: db}, nil
}

// ---- the fleet Discord bot's memory (controldiscord.go) ----

type DiscordMsg struct {
	MsgID string
	Sig   string
	Final bool
}

func (s *CStore) DiscordMsg(host string, updateID int64) (*DiscordMsg, error) {
	m := &DiscordMsg{}
	err := s.db.QueryRow(`SELECT msg_id, sig, final FROM discord_msgs WHERE host=? AND update_id=?`, host, updateID).Scan(&m.MsgID, &m.Sig, &m.Final)
	if err != nil {
		return nil, err
	}
	return m, nil
}

func (s *CStore) SaveDiscordMsg(host string, updateID int64, msgID, sig string, final bool) error {
	_, err := s.db.Exec(`INSERT INTO discord_msgs(host, update_id, msg_id, sig, final, at) VALUES(?,?,?,?,?,?)
ON CONFLICT(host, update_id) DO UPDATE SET msg_id=excluded.msg_id, sig=excluded.sig, final=excluded.final, at=excluded.at`,
		host, updateID, msgID, sig, final, time.Now().UTC().Format(time.RFC3339))
	return err
}

// DiscordEventsAt is the newest event of host already posted (known=false:
// the bot hasn't seen this host yet).
func (s *CStore) DiscordEventsAt(host string) (at time.Time, known bool) {
	var v string
	if s.db.QueryRow(`SELECT events_at FROM discord_seen WHERE host=?`, host).Scan(&v) != nil {
		return time.Time{}, false
	}
	at, _ = time.Parse(time.RFC3339Nano, v)
	return at, true
}

func (s *CStore) SetDiscordEventsAt(host string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO discord_seen(host, events_at) VALUES(?,?) ON CONFLICT(host) DO UPDATE SET events_at=excluded.events_at`,
		host, at.UTC().Format(time.RFC3339Nano))
	return err
}

// newToken: 32 random bytes. Only its SHA-256 is stored, so a copy of the
// database can't be used to pose as a host.
func newToken() (token, hash string) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand doesn't fail on supported platforms
	}
	token = "mrdna_" + base64.RawURLEncoding.EncodeToString(b)
	return token, tokenHash(token)
}

func tokenHash(t string) string {
	s := sha256.Sum256([]byte(t))
	return hex.EncodeToString(s[:])
}

var errHostExists = errors.New("a host with that name already exists")

func (s *CStore) CreateHost(name, by string) (string, error) {
	if !hostNameRe.MatchString(name) {
		return "", fmt.Errorf("host name: letters, digits, '.', '_' and '-' only (max 63), starting with a letter or digit")
	}
	tok, hash := newToken()
	res, err := s.db.Exec(`INSERT INTO hosts(name,token_hash,created_at,created_by) VALUES(?,?,?,?) ON CONFLICT(name) DO NOTHING`,
		name, hash, now(), by)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", errHostExists
	}
	s.AddEvent(name, "info", "host added by "+by)
	return tok, nil
}

// RotateToken makes a new token; the old one stops working at once.
func (s *CStore) RotateToken(name, by string) (string, error) {
	tok, hash := newToken()
	res, err := s.db.Exec(`UPDATE hosts SET token_hash=? WHERE name=?`, hash, name)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", sql.ErrNoRows
	}
	s.AddEvent(name, "warn", "new token made by "+by+": the old one no longer works")
	return tok, nil
}

func (s *CStore) DeleteHost(name, by string) error {
	res, err := s.db.Exec(`DELETE FROM hosts WHERE name=?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	_, _ = s.db.Exec(`DELETE FROM actions WHERE host=?`, name)
	s.AddEvent(name, "warn", "host removed by "+by+": its token no longer works")
	return nil
}

const hostCols = `name,created_at,created_by,last_seen,last_ip,version,report,report_at`

func scanHost(row interface{ Scan(...any) error }) (*Host, error) {
	var h Host
	var created, seen, rep, repAt string
	if err := row.Scan(&h.Name, &created, &h.CreatedBy, &seen, &h.LastIP, &h.Version, &rep, &repAt); err != nil {
		return nil, err
	}
	h.CreatedAt, _ = time.Parse(time.RFC3339, created)
	h.LastSeen, _ = time.Parse(time.RFC3339, seen)
	h.ReportAt, _ = time.Parse(time.RFC3339, repAt)
	if rep != "" {
		var r Report
		if json.Unmarshal([]byte(rep), &r) == nil {
			h.Report = &r
		}
	}
	return &h, nil
}

func (s *CStore) Host(name string) (*Host, error) {
	return scanHost(s.db.QueryRow(`SELECT `+hostCols+` FROM hosts WHERE name=?`, name))
}

func (s *CStore) HostByToken(token string) (*Host, error) {
	if token == "" {
		return nil, sql.ErrNoRows
	}
	return scanHost(s.db.QueryRow(`SELECT `+hostCols+` FROM hosts WHERE token_hash=?`, tokenHash(token)))
}

func (s *CStore) Hosts() ([]*Host, error) {
	rows, err := s.db.Query(`SELECT ` + hostCols + ` FROM hosts ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Host
	for rows.Next() {
		h, err := scanHost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// SaveCheckin records that the host is alive and, when it sent one, its
// new report (nil report = unchanged).
func (s *CStore) SaveCheckin(name, ip, version string, report []byte) error {
	if report != nil {
		_, err := s.db.Exec(`UPDATE hosts SET last_seen=?, last_ip=?, version=?, report=?, report_at=? WHERE name=?`,
			now(), ip, version, string(report), now(), name)
		return err
	}
	_, err := s.db.Exec(`UPDATE hosts SET last_seen=?, last_ip=?, version=? WHERE name=?`, now(), ip, version, name)
	return err
}

// ---- actions ----

func (s *CStore) QueueAction(host, kind string, updateID int64, label, by string) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO actions(host,kind,update_id,label,by,status,created_at) VALUES(?,?,?,?,?,'queued',?)`,
		host, kind, updateID, label, by, now())
	if err != nil {
		return 0, err
	}
	_, _ = s.db.Exec(`DELETE FROM actions WHERE id <= (SELECT MAX(id) - 5000 FROM actions)`)
	return res.LastInsertId()
}

// TakeActions hands the host what's waiting for it: new actions, and ones
// sent a while ago that never got a result. Old ones expire instead, so a
// click doesn't fire hours later when a host comes back.
func (s *CStore) TakeActions(host string) ([]Action, error) {
	expire := time.Now().Add(-actionExpireAfter).UTC().Format(time.RFC3339)
	resend := time.Now().Add(-actionResendAfter).UTC().Format(time.RFC3339)
	if res, err := s.db.Exec(`UPDATE actions SET status='expired', done_at=?, result='the host didn''t pick this up within an hour'
WHERE host=? AND status IN ('queued','sent') AND created_at < ?`, now(), host, expire); err != nil {
		return nil, err
	} else if n, _ := res.RowsAffected(); n > 0 {
		s.AddEvent(host, "warn", fmt.Sprintf("%d action(s) expired: the host didn't pick them up within an hour", n))
	}
	rows, err := s.db.Query(`SELECT id,kind,update_id,by FROM actions WHERE host=? AND (status='queued' OR (status='sent' AND sent_at < ?)) ORDER BY id`,
		host, resend)
	if err != nil {
		return nil, err
	}
	var out []Action
	for rows.Next() {
		var a Action
		if err := rows.Scan(&a.ID, &a.Kind, &a.UpdateID, &a.By); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, a)
	}
	rows.Close()
	for _, a := range out {
		_, _ = s.db.Exec(`UPDATE actions SET status='sent', sent_at=? WHERE id=?`, now(), a.ID)
	}
	return out, rows.Err()
}

// FinishAction stores a host's result. Only that host's own actions count.
func (s *CStore) FinishAction(host string, r ActionResult) (*QAction, error) {
	status := "failed"
	if r.OK {
		status = "done"
	}
	res, err := s.db.Exec(`UPDATE actions SET status=?, result=?, done_at=? WHERE id=? AND host=? AND status IN ('queued','sent')`,
		status, truncate(r.Msg, 1000), now(), r.ID, host)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil // already finished (a resend) or not this host's
	}
	return s.Action(r.ID)
}

const actCols = `id,host,kind,update_id,label,by,status,result,created_at,done_at`

func scanAction(row interface{ Scan(...any) error }) (*QAction, error) {
	var a QAction
	var created, done string
	if err := row.Scan(&a.ID, &a.Host, &a.Kind, &a.UpdateID, &a.Label, &a.By, &a.Status, &a.Result, &created, &done); err != nil {
		return nil, err
	}
	a.CreatedAt, _ = time.Parse(time.RFC3339, created)
	a.DoneAt, _ = time.Parse(time.RFC3339, done)
	return &a, nil
}

func (s *CStore) Action(id int64) (*QAction, error) {
	return scanAction(s.db.QueryRow(`SELECT `+actCols+` FROM actions WHERE id=?`, id))
}

func (s *CStore) RecentActions(host string, limit int) ([]*QAction, error) {
	rows, err := s.db.Query(`SELECT `+actCols+` FROM actions WHERE host=? ORDER BY id DESC LIMIT ?`, host, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*QAction
	for rows.Next() {
		a, err := scanAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---- log ----

func (s *CStore) AddEvent(host, level, msg string) {
	_, _ = s.db.Exec(`INSERT INTO events(at,key,level,msg) VALUES(?,?,?,?)`, now(), host, level, msg)
	_, _ = s.db.Exec(`DELETE FROM events WHERE id <= (SELECT MAX(id) - 2000 FROM events)`)
}

// RecentEvents: the whole log, or one host's (host != "").
func (s *CStore) RecentEvents(host string, limit int) ([]Event, error) {
	q, args := `SELECT at,key,level,msg FROM events ORDER BY id DESC LIMIT ?`, []any{limit}
	if host != "" {
		q, args = `SELECT at,key,level,msg FROM events WHERE key=? ORDER BY id DESC LIMIT ?`, []any{host, limit}
	}
	rows, err := s.db.Query(q, args...)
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
