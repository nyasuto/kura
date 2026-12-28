package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// lostChange matches what clients notice if a change that they know of is gone. The
// content of the older record that is there instead may have been swept.
const lostChange = "after version|have replaced|can only be one of|but it was|is gone after|object is damaged"

// brokenVersions are mistakes that the clients of the soak must notice, without
// help from the checks of the program. Each replaces a part of
// one source file. If that part has changed, find the new place for the same
// mistake. The first failure must match want, which is not the case if the version
// is broken in another way.
var brokenVersions = []struct {
	name, file, old, new, want string
}{
	{
		"confirms before the record is stored", "store/store.go",
		"	if err := s.publish(temp, s.layout.record(next.Name)); err != nil {\n		return Record{}, err\n	}\n",
		"	go func() {\n		time.Sleep(10 * time.Millisecond)\n		_ = s.publish(temp, s.layout.record(next.Name))\n	}()\n",
		lostChange,
	},
	{
		"shows a change before it is stored", "store/store.go",
		"	temp, err := writeTemp(s.disk, s.layout.tmp(), data)\n",
		"	s.mu.Lock()\n	s.index.set(next)\n	s.mu.Unlock()\n	time.Sleep(10 * time.Millisecond)\n	temp, err := writeTemp(s.disk, s.layout.tmp(), data)\n",
		lostChange,
	},
	{
		"stores the record before the content", "store/store.go",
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
		"object is damaged",
	},
	{
		"does not check the condition again", "store/store.go",
		"current, err := s.expect(request.Name, request.Condition)", "current, err := s.expect(request.Name, Condition{})",
		"have replaced|can only be one of|found in the history",
	},
	{
		"stores what came before the connection broke", "store/store.go",
		"	if source.err != nil {\n", "	if source.err != nil {\n		err = nil\n	}\n	if false {\n",
		"nobody has stored|but it was|can only be one of|although",
	},
	{
		"sweeps while a change is under way", "store/sweep.go",
		"	s.commit.Lock()\n	defer s.commit.Unlock()\n", "",
		"object is damaged",
	},
	{
		"drops some answers", "server/object.go",
		"	setRecordHeaders(w, record)\n	if created {\n",
		"	if record.Version%5 == 0 {\n		panic(http.ErrAbortHandler)\n	}\n	setRecordHeaders(w, record)\n	if created {\n",
		"no answer although the server was running",
	},
}

func TestSoakNoticesBrokenVersions(t *testing.T) {
	for _, broken := range brokenVersions {
		t.Run(broken.name, func(t *testing.T) {
			t.Parallel()
			path, err := filepath.Abs(filepath.Join("../internal", broken.file))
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
			replacement := filepath.Join(dir, filepath.Base(broken.file))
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
			if len(failures) == 0 {
				t.Fatal("the soak has noticed nothing")
			}
			if !regexp.MustCompile(broken.want).MatchString(failures[0]) {
				t.Errorf("the version is broken in another way than intended: %s", failures[0])
			}
			t.Log(failures[0])
		})
	}
}
