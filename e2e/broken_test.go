package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// brokenVersions are mistakes that the clients of the soak must notice, without
// help from the checks of the program. Each replaces a part of
// one source file. If that part has changed, find the new place for the same
// mistake.
var brokenVersions = []struct {
	name, file, old, new string
}{
	{
		"confirms before the record is stored", "store.go",
		"	if err := s.publish(temp, s.layout.record(next.Name)); err != nil {\n		return Record{}, err\n	}\n",
		"	go func() {\n		time.Sleep(10 * time.Millisecond)\n		_ = s.publish(temp, s.layout.record(next.Name))\n	}()\n",
	},
	{
		"shows a change before it is stored", "store.go",
		"	temp, err := writeTemp(s.disk, s.layout.tmp(), data)\n",
		"	s.mu.Lock()\n	s.index.set(next)\n	s.mu.Unlock()\n	time.Sleep(10 * time.Millisecond)\n	temp, err := writeTemp(s.disk, s.layout.tmp(), data)\n",
	},
	{
		"stores the record before the content", "store.go",
		`	if err := s.publish(content.path, s.layout.blob(content.hash)); err != nil {
		return Record{}, false, err
	}
	s.forgetDamage(content.hash)
	record, err = s.replaceRecord(current, Record{Hash: content.hash, Size: content.size, Type: request.Type})
	return record, current.Deleted, err
`,
		`	record, err = s.replaceRecord(current, Record{Hash: content.hash, Size: content.size, Type: request.Type})
	if err != nil {
		return Record{}, false, err
	}
	return record, current.Deleted, s.publish(content.path, s.layout.blob(content.hash))
`,
	},
	{
		"does not check the condition again", "store.go",
		"current, err := s.expect(request.Name, request.Condition)", "current, err := s.expect(request.Name, Condition{})",
	},
	{
		"stores what came before the connection broke", "store.go",
		"	if source.err != nil {\n", "	if source.err != nil {\n		err = nil\n	}\n	if false {\n",
	},
	{
		"sweeps while a change is under way", "sweep.go",
		"	s.commit.Lock()\n	defer s.commit.Unlock()\n", "",
	},
}

func TestSoakNoticesBrokenVersions(t *testing.T) {
	for _, broken := range brokenVersions {
		t.Run(broken.name, func(t *testing.T) {
			t.Parallel()
			path, err := filepath.Abs(filepath.Join("../internal/store", broken.file))
			if err != nil {
				t.Fatal(err)
			}
			source, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if count := strings.Count(string(source), broken.old); count != 1 {
				t.Fatalf("%s has %d places for the mistake, want 1", broken.file, count)
			}
			dir := t.TempDir()
			replacement := filepath.Join(dir, broken.file)
			overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{path: replacement}})
			if err != nil {
				t.Fatal(err)
			}
			for file, content := range map[string]string{
				replacement:                        strings.Replace(string(source), broken.old, broken.new, 1),
				filepath.Join(dir, "overlay.json"): string(overlay),
			} {
				if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			stats, failures := soak(t, build(t, "-overlay", filepath.Join(dir, "overlay.json")), true, seed(t), 200)
			t.Log(stats)
			switch {
			case len(failures) == 0:
				t.Error("the soak has noticed nothing")
			case strings.Contains(failures[0], "the server"): // Did not start, answer or end properly
				t.Errorf("the version is broken in another way than intended: %s", failures[0])
			default:
				t.Log(failures[0])
			}
		})
	}
}
