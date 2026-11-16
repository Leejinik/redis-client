package profile

import "testing"

func TestMigrateFoldsMariaDBIntoRedisProfile(t *testing.T) {
	f := file{Profiles: []Profile{
		{ID: "r1", Name: "daniell", Nodes: []string{"172.17.64.130", "172.17.64.131"}, Password: "redispw"},
		{ID: "r2", Name: "trunk", Nodes: []string{"172.17.64.24"}, Password: "redispw2"},
		{ID: "m1", Name: "daniell DB", Kind: KindMariaDB, Nodes: []string{"172.17.64.133"}, DBPort: 3306, DBUser: "root", Password: "dbpw", Database: "liz"},
	}}
	got, changed := migrate(f)
	if !changed || len(got.Profiles) != 2 {
		t.Fatalf("changed=%v profiles=%d", changed, len(got.Profiles))
	}
	r := got.Profiles[0]
	if r.ID != "r1" || r.DBUser != "root" || r.DBPassword != "dbpw" || r.Password != "redispw" ||
		len(r.DBNodes) != 1 || r.DBNodes[0] != "172.17.64.133" {
		t.Fatalf("not merged into daniell: %+v", r)
	}
	if got.Profiles[1].HasDB() {
		t.Fatalf("trunk got DB settings: %+v", got.Profiles[1])
	}
}

func TestMigrateSharedIPWinsAndUnmatchedIsKept(t *testing.T) {
	f := file{Profiles: []Profile{
		{ID: "a", Nodes: []string{"10.0.0.1"}, Password: "x"},
		{ID: "b", Nodes: []string{"10.0.0.2"}, Password: "y"},
		{ID: "m1", Kind: KindMariaDB, Nodes: []string{"10.0.0.2"}, DBUser: "u", Password: "p"},
		{ID: "m2", Kind: KindMariaDB, Nodes: []string{"10.0.0.4"}, DBUser: "u", Password: "p"}, // next to a (b is taken) → a
		{ID: "m3", Kind: KindMariaDB, Nodes: []string{"192.168.9.9"}, DBUser: "u", Password: "p"},
	}}
	got, _ := migrate(f)
	byID := map[string]Profile{}
	for _, p := range got.Profiles {
		byID[p.ID] = p
		if p.Kind != "" {
			t.Fatalf("kind left on %s", p.ID)
		}
	}
	if byID["b"].DBUser != "u" || byID["a"].DBUser != "u" {
		t.Fatalf("a=%+v b=%+v", byID["a"], byID["b"])
	}
	m3, ok := byID["m3"]
	if !ok || m3.Password != "" || m3.DBPassword != "p" || m3.DBHosts()[0] != "192.168.9.9" {
		t.Fatalf("unmatched profile: %+v ok=%v", m3, ok)
	}
	if _, ok := byID["m1"]; ok {
		t.Fatal("m1 should be merged away")
	}
}

func TestMigrateAmbiguousSubnetKeepsSeparate(t *testing.T) {
	f := file{Profiles: []Profile{
		{ID: "a", Nodes: []string{"172.17.64.24"}},
		{ID: "b", Nodes: []string{"172.17.64.130"}},
		{ID: "m", Kind: KindMariaDB, Nodes: []string{"172.17.64.200"}, DBUser: "u"},
	}}
	got, _ := migrate(f)
	if len(got.Profiles) != 3 || got.Profiles[0].HasDB() || got.Profiles[1].HasDB() {
		t.Fatalf("%+v", got.Profiles)
	}
}
