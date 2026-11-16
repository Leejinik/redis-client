// Package profile persists Redis Sentinel connection profiles to
// ~/.redis-client/profiles.json. The store mirrors the pattern used by the
// sibling Liz tools (infra-diag, liz-checkpoint-tool): a single JSON file,
// upsert-by-UUID, thread-safe.
package profile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Default ports/name for a Liz Redis Sentinel deployment.
const (
	DefaultRedisPort    = 5000
	DefaultSentinelPort = 26379
	DefaultMasterName   = "mymaster"
	DefaultDBPort       = 3306
	DefaultDatabase     = "liz"
)

// KindMariaDB marks the separate MariaDB-only profiles of the 10-29 build.
// MariaDB is not a target of its own: it is logged in alongside Redis so the
// app can explain Redis values (checkpoint name, unit, conversion, device).
// load() folds such profiles into the Redis profile of the same servers.
const KindMariaDB = "mariadb"

// Profile is one Liz environment: its Redis Sentinel, plus (optionally) the
// MariaDB login used to explain Redis values. The node list length is
// arbitrary (1..N) — discovery enumerates the real master/replicas at runtime,
// so the same profile shape serves any topology size.
type Profile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind,omitempty"` // legacy only: KindMariaDB on 10-29 profiles, migrated by load()

	Nodes            []string          `json:"nodes"`            // ordered redis node IPs/hosts
	RedisPort        int               `json:"redisPort"`        // default 5000
	SentinelPort     int               `json:"sentinelPort"`     // default 26379
	MasterName       string            `json:"masterName"`       // default "mymaster"
	Password         string            `json:"password"`         // redis requirepass
	SentinelPassword string            `json:"sentinelPassword"` // usually empty
	Aliases          map[string]string `json:"aliases"`          // manual hostname->IP overrides
	ReadOnly         bool              `json:"readOnly"`         // safety switch; default true

	// MariaDB login (optional — empty DBUser means Redis only). The app only
	// reads from it, to explain checkpoint values.
	DBNodes    []string `json:"dbNodes"`    // empty = same servers as Nodes
	DBPort     int      `json:"dbPort"`     // default 3306
	DBUser     string   `json:"dbUser"`     // login account
	DBPassword string   `json:"dbPassword"` // login password
	Database   string   `json:"database"`   // default "liz"

	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// WithDefaults fills in zero-valued ports/master name so callers never have to.
func (p Profile) WithDefaults() Profile {
	if p.RedisPort == 0 {
		p.RedisPort = DefaultRedisPort
	}
	if p.SentinelPort == 0 {
		p.SentinelPort = DefaultSentinelPort
	}
	if p.MasterName == "" {
		p.MasterName = DefaultMasterName
	}
	if p.DBPort == 0 {
		p.DBPort = DefaultDBPort
	}
	if p.Database == "" {
		p.Database = DefaultDatabase
	}
	return p
}

// HasDB reports whether the profile also logs in to MariaDB.
func (p Profile) HasDB() bool { return p.DBUser != "" }

// DBHosts are the MariaDB servers to try, in order: the explicit list, else
// the Redis servers (Liz runs both on the same machines).
func (p Profile) DBHosts() []string {
	if len(p.DBNodes) > 0 {
		return p.DBNodes
	}
	return p.Nodes
}

// migrate folds each legacy MariaDB-only profile into the Redis profile of the
// same environment: one that shares a server IP, else the one whose servers
// sit right next to the DB in the same /24 (Liz environments take a short run
// of addresses, e.g. Redis .130~.132 and DB VIP .133, while several
// environments share one /24). With no clear match the profile is kept and
// becomes a Redis profile whose Redis password still has to be filled in.
func migrate(f file) (file, bool) {
	var redis, legacy []Profile
	for _, p := range f.Profiles {
		if p.Kind == KindMariaDB {
			legacy = append(legacy, p)
		} else {
			p.Kind = ""
			redis = append(redis, p)
		}
	}
	if len(legacy) == 0 {
		return f, false
	}
	for _, m := range legacy {
		nodes, port, user, pw, schema := append([]string(nil), m.Nodes...), m.DBPort, m.DBUser, m.Password, m.Database
		db := func(p *Profile) {
			p.DBNodes, p.DBPort, p.DBUser, p.DBPassword, p.Database = nodes, port, user, pw, schema
		}
		if i := matchRedis(redis, m.Nodes); i >= 0 {
			db(&redis[i])
			continue
		}
		m.Kind = ""
		m.Password = "" // it was the DB password
		db(&m)
		redis = append(redis, m)
	}
	f.Profiles = redis
	return f, true
}

func matchRedis(redis []Profile, dbNodes []string) int {
	for i, r := range redis {
		if r.HasDB() {
			continue
		}
		for _, a := range r.Nodes {
			for _, b := range dbNodes {
				if a == b {
					return i
				}
			}
		}
	}
	const near = 4
	found, best, tie := -1, near+1, false
	for i, r := range redis {
		if r.HasDB() {
			continue
		}
		d := gap(r.Nodes, dbNodes)
		switch {
		case d < best:
			found, best, tie = i, d, false
		case d == best:
			tie = true
		}
	}
	if found < 0 || tie {
		return -1
	}
	return found
}

// gap is the smallest last-octet distance between an address of a and one of
// b in the same /24; a large number when none share a /24.
func gap(a, b []string) int {
	split := func(ip string) (string, int, bool) {
		i := strings.LastIndex(ip, ".")
		if i <= 0 {
			return "", 0, false
		}
		n, err := strconv.Atoi(ip[i+1:])
		return ip[:i], n, err == nil
	}
	best := 1 << 30
	for _, x := range a {
		nx, ox, okx := split(x)
		for _, y := range b {
			ny, oy, oky := split(y)
			if !okx || !oky || nx != ny {
				continue
			}
			d := ox - oy
			if d < 0 {
				d = -d
			}
			if d < best {
				best = d
			}
		}
	}
	return best
}

type file struct {
	Version  int       `json:"version"`
	Profiles []Profile `json:"profiles"`
}

type Store struct {
	mu   sync.Mutex
	path string
}

// New opens (creating if needed) ~/.redis-client/profiles.json.
func New() (*Store, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("home dir: %w", err)
	}
	dir := filepath.Join(home, ".redis-client")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", dir, err)
	}
	return &Store{path: filepath.Join(dir, "profiles.json")}, nil
}

func (s *Store) Path() string { return s.path }

func (s *Store) load() (file, error) {
	var f file
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return file{Version: 1}, nil
	}
	if err != nil {
		return f, err
	}
	if len(data) == 0 {
		return file{Version: 1}, nil
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return f, fmt.Errorf("parse %s: %w", s.path, err)
	}
	if f.Version == 0 {
		f.Version = 1
	}
	if mf, changed := migrate(f); changed {
		if err := s.save(mf); err != nil {
			return f, fmt.Errorf("merge MariaDB profiles: %w", err)
		}
		f = mf
	}
	return f, nil
}

func (s *Store) save(f file) error {
	f.Version = 1
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	// atomic write: tmp + rename
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) List() ([]Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.load()
	if err != nil {
		return nil, err
	}
	sort.Slice(f.Profiles, func(i, j int) bool { return f.Profiles[i].Name < f.Profiles[j].Name })
	if f.Profiles == nil {
		f.Profiles = []Profile{}
	}
	return f.Profiles, nil
}

func (s *Store) Get(id string) (Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.load()
	if err != nil {
		return Profile{}, err
	}
	for _, p := range f.Profiles {
		if p.ID == id {
			return p, nil
		}
	}
	return Profile{}, fmt.Errorf("profile %s not found", id)
}

// Save upserts by ID (assigning a new UUID if empty) and returns the record.
func (s *Store) Save(p Profile) (Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.Name == "" {
		return p, fmt.Errorf("profile name is required")
	}
	if len(p.Nodes) == 0 {
		return p, fmt.Errorf("at least one node is required")
	}
	f, err := s.load()
	if err != nil {
		return p, err
	}
	now := time.Now().UTC()
	if p.ID == "" {
		p.ID = uuid.NewString()
		p.CreatedAt = now
	}
	p.UpdatedAt = now

	found := false
	for i, existing := range f.Profiles {
		if existing.ID == p.ID {
			if p.CreatedAt.IsZero() {
				p.CreatedAt = existing.CreatedAt
			}
			f.Profiles[i] = p
			found = true
			break
		}
	}
	if !found {
		f.Profiles = append(f.Profiles, p)
	}
	if err := s.save(f); err != nil {
		return p, err
	}
	return p, nil
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.load()
	if err != nil {
		return err
	}
	out := f.Profiles[:0]
	for _, p := range f.Profiles {
		if p.ID != id {
			out = append(out, p)
		}
	}
	f.Profiles = out
	return s.save(f)
}
