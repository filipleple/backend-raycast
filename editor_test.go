package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditorData(t *testing.T) {
	a := seedContentRepo(t)
	d, err := a.loadEditorData()
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Levels) == 0 || d.Levels[0].Tiles != "TILES.csv" || d.Levels[0].Music != "MUSIC.csv" {
		t.Fatalf("base level should come first with its music grid, got %+v", d.Levels)
	}
	for _, l := range d.Levels {
		if l.Tiles == "DOV_TILES.csv" && l.Music != "" {
			t.Fatalf("DOV level has no music file, got %q", l.Music)
		}
	}
	for _, name := range []string{"TILES.csv", "MUSIC.csv", "DOV_TILES.csv"} {
		f, ok := d.Files[name]
		if !ok || f.Hash == "" || f.Text == "" {
			t.Fatalf("missing editable file %s", name)
		}
	}
	if _, ok := d.Files["definitions.csv"]; ok {
		t.Fatal("definitions.csv must not be offered as an editable level file")
	}
	byID := map[string]editorDef{}
	for _, def := range d.Defs {
		byID[def.ID] = def
	}
	if got := byID["0100"].WallTex; got != "textures/walls/stonewall.gif" {
		t.Fatalf("stonewall wall texture = %q", got)
	}
	if got := byID["0200"].FlatTex; got != "textures/floors+ceilings/grass.gif" {
		t.Fatalf("grass flat texture = %q", got)
	}
	if byID["0405"].Portal != "DOV_TILES.csv" {
		t.Fatalf("portal column not carried: %+v", byID["0405"])
	}
	if len(d.Zones) == 0 || d.Zones[0].ID != "M0000" {
		t.Fatalf("music zones not loaded: %+v", d.Zones)
	}
}

func TestEditorSave(t *testing.T) {
	a := seedContentRepo(t)
	admin := User{Username: "admin"}
	d, err := a.loadEditorData()
	if err != nil {
		t.Fatal(err)
	}
	orig := d.Files["TILES.csv"]

	// turn the first stone wall into brick
	edited := strings.Replace(orig.Text, "0209\n0100\n0211", "0209\n0101\n0211", 1)
	if edited == orig.Text {
		t.Fatal("fixture: no stone wall cell to edit")
	}

	t.Run("not editable", func(t *testing.T) {
		for _, name := range []string{"definitions.csv", "../TILES.csv", "NEW_TILES.csv"} {
			_, _, err := a.saveEditorFiles(admin, map[string]string{name: "x"}, map[string]string{name: ""})
			if !errors.Is(err, errEditorBadFile) {
				t.Fatalf("%s: want errEditorBadFile, got %v", name, err)
			}
		}
	})

	t.Run("stale base", func(t *testing.T) {
		_, _, err := a.saveEditorFiles(admin, map[string]string{"TILES.csv": edited}, map[string]string{"TILES.csv": "deadbeef"})
		if !errors.Is(err, errEditorConflict) {
			t.Fatalf("want errEditorConflict, got %v", err)
		}
	})

	t.Run("invalid", func(t *testing.T) {
		broken := strings.Replace(orig.Text, "0209\n0100\n0211", "0209\n0100", 1)
		_, _, err := a.saveEditorFiles(admin, map[string]string{"TILES.csv": broken}, map[string]string{"TILES.csv": orig.Hash})
		if !errors.Is(err, errEditorInvalid) {
			t.Fatalf("want errEditorInvalid, got %v", err)
		}
		if b, _ := os.ReadFile(filepath.Join(a.contentAbs, "TILES.csv")); string(b) != orig.Text {
			t.Fatal("rejected save modified TILES.csv")
		}
	})

	t.Run("ok", func(t *testing.T) {
		hashes, sha, err := a.saveEditorFiles(admin, map[string]string{"TILES.csv": edited}, map[string]string{"TILES.csv": orig.Hash})
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(a.contentAbs, "TILES.csv")); string(b) != edited {
			t.Fatal("TILES.csv not written")
		}
		if sha == "" || hashes["TILES.csv"] != fileHash([]byte(edited)) {
			t.Fatalf("sha=%q hashes=%v", sha, hashes)
		}
		if subj, _ := a.git("log", "-1", "--format=%s %an"); strings.TrimSpace(subj) != "editor: TILES.csv admin" {
			t.Fatalf("commit = %q", subj)
		}
		// the old base is now stale
		_, _, err = a.saveEditorFiles(admin, map[string]string{"TILES.csv": orig.Text}, map[string]string{"TILES.csv": orig.Hash})
		if !errors.Is(err, errEditorConflict) {
			t.Fatalf("second save on stale base: want conflict, got %v", err)
		}
	})
}

// TestEditorCSVRoundTrip runs the editor page's CSV parser and serializer
// under Node over every level file: an untouched file must come back byte for
// byte, so a save changes only the cells that were painted.
func TestEditorCSVRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("needs node")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	page, err := os.ReadFile("templates/editor.html")
	if err != nil {
		t.Fatal(err)
	}
	src := string(page)
	start := strings.Index(src, "function parseCSV")
	end := strings.Index(src, "// ---- level model")
	if start < 0 || end < start {
		t.Fatal("parseCSV/serializeCSV not found in editor.html")
	}
	script := src[start:end] + `
const fs = require("fs");
for (const f of process.argv.slice(1)) {
    const text = fs.readFileSync(f, "utf8");
    if (serializeCSV(parseCSV(text)) !== text) { console.log("MISMATCH " + f); process.exitCode = 1; }
}`
	files, _ := filepath.Glob("content/*.csv")
	cmd := exec.Command("node", append([]string{"-e", script}, files...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("round trip failed: %v\n%s", err, out)
	}
}
