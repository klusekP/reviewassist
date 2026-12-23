package services

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestStoreJiraKeysAndAllReviews(t *testing.T) {
	s := openTestStore(t)
	for i, keys := range [][]string{nil, {"ABC-1", "ABC-2"}} {
		if err := s.SaveReview(&ReviewRecord{ProjectID: 1, IID: 10 + i, Review: []byte(`{}`), JiraKeys: keys}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SaveReview(&ReviewRecord{ProjectID: 2, IID: 10, Review: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}

	all, err := s.AllReviews(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("all reviews = %d, want 3", len(all))
	}
	if all[0].ProjectID != 2 {
		t.Errorf("not newest first: %+v", all[0])
	}
	if got := all[1].JiraKeys; len(got) != 2 || got[0] != "ABC-1" || got[1] != "ABC-2" {
		t.Errorf("jira keys = %v", got)
	}
	if all[2].JiraKeys == nil || len(all[2].JiraKeys) != 0 {
		t.Errorf("empty jira keys should be [] (not null): %#v", all[2].JiraKeys)
	}
	if err := s.SaveReview(&ReviewRecord{ProjectID: 2, IID: 10, Review: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if latest, _ := s.LatestReviews(0, 100); len(latest) != 3 || latest[0].Run != 2 || latest[1].Run != 1 {
		t.Errorf("runs of latest reviews = %+v", latest)
	}
	if p1, _ := s.AllReviews(1, 100); len(p1) != 2 {
		t.Errorf("project filter = %d, want 2", len(p1))
	}
}

// A database created before jira_keys existed is migrated on open.
func TestStoreMigratesJiraKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE reviews (
		id INTEGER PRIMARY KEY AUTOINCREMENT, project_id INTEGER NOT NULL, iid INTEGER NOT NULL,
		sha TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '', verdict TEXT NOT NULL DEFAULT '',
		score INTEGER NOT NULL DEFAULT 0, engine TEXT NOT NULL DEFAULT '', review TEXT NOT NULL, created_at TEXT NOT NULL);
		INSERT INTO reviews (project_id, iid, review, created_at) VALUES (1, 5, '{}', '2026-01-01T00:00:00Z');`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	recs, err := s.ReviewHistory(1, 5)
	if err != nil || len(recs) != 1 {
		t.Fatalf("history after migration: %v %v", recs, err)
	}
	if err := s.SaveReview(&ReviewRecord{ProjectID: 1, IID: 5, Review: []byte(`{}`), JiraKeys: []string{"X-1"}}); err != nil {
		t.Fatal(err)
	}
}
