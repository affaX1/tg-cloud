package telegram

import (
	"path/filepath"
	"testing"

	bolt "go.etcd.io/bbolt"
)

// Which messages may be deleted is the one thing here that can lose files.
func TestLoose(t *testing.T) {
	db, err := bolt.Open(filepath.Join(t.TempDir(), "x"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	do := func(step func(tx *bolt.Tx) error) error { return db.Update(step) }
	must := func(step func(tx *bolt.Tx) error) {
		t.Helper()
		if err := do(step); err != nil {
			t.Fatal(err)
		}
	}
	must(func(tx *bolt.Tx) error {
		for _, name := range buckets {
			if _, err := tx.CreateBucket(name); err != nil {
				return err
			}
		}
		return nil
	})
	one, two := part{message{1, 1}, 5}, part{message{1, 2}, 5}
	loose := func(want string) {
		t.Helper()
		got := ""
		_ = db.View(func(tx *bolt.Tx) error {
			return tx.Bucket(bLoose).ForEach(func(key, how []byte) error {
				got += string(rune('0'+messageOf(key).ID)) + string(how)
				return nil
			})
		})
		if got != want {
			t.Fatalf("loose: %q, want %q", got, want)
		}
	}
	write := func(p string, parts ...part) func(tx *bolt.Tx) error {
		return func(tx *bolt.Tx) error { return put(tx, p, &node{Size: 5, Parts: parts}) }
	}
	must(write("a/x", one, two))
	must(write("a/copy", one, two))
	loose("")
	must(func(tx *bolt.Tx) error { return remove(tx, "a/x") })
	loose("") // the copy still has them
	must(write("a/copy", two))
	loose("1g")
	must(write("a/copy", two)) // the same parts again: nothing leaves
	loose("1g")
	must(write("b/back", one)) // taken again before Telegram was asked
	loose("")
	must(func(tx *bolt.Tx) error {
		id, err := folder(tx, "b", false)
		if err != nil {
			return err
		}
		return clear(tx, id)
	})
	loose("1g")
	must(func(tx *bolt.Tx) error { return tx.Bucket(bLoose).Put(one.key(), leaving) })
	if do(write("late", one)) == nil {
		t.Fatal("a file took a part that is being deleted")
	}
	loose("1l")
	if db.View(func(tx *bolt.Tx) error { _, _, err := file(tx, "late"); return err }) == nil {
		t.Fatal("half of a change was kept")
	}
}
