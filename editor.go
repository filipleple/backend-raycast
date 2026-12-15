package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"raycast/game"
)

// The level editor edits the level grids (*TILES.csv) and their music-zone
// grids (*MUSIC.csv) in the browser and saves them through the same gate as a
// sheet sync: validate against the live assets, write, commit, hot-reload.

//go:embed templates/editor.html
var editorHTML []byte

var (
	errEditorConflict = errors.New("conflict")
	errEditorBadFile  = errors.New("bad file")
	errEditorInvalid  = errors.New("invalid content")
)

// editorFile is one editable CSV as the editor sees it. Hash identifies the
// on-disk bytes the browser started from; a save must present it back.
type editorFile struct {
	Text string `json:"text"`
	Hash string `json:"hash"`
}

type editorDef struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Transparency bool   `json:"transparency"`
	WalkThrough  bool   `json:"walk_through"`
	Wall         bool   `json:"wall"`
	Floor        bool   `json:"floor"`
	Door         bool   `json:"door"`
	Picture      bool   `json:"picture"`
	Portal       string `json:"portal,omitempty"`
	WallTex      string `json:"wall_tex,omitempty"` // content path as an upright pane
	FlatTex      string `json:"flat_tex,omitempty"` // content path as floor/ceiling
}

type editorZone struct {
	ID   string `json:"id"`
	File string `json:"file"`
}

type editorLevel struct {
	Tiles string `json:"tiles"`
	Music string `json:"music,omitempty"` // "" = level has no zone grid
}

type editorData struct {
	Defs   []editorDef           `json:"defs"`
	Zones  []editorZone          `json:"zones"`
	Levels []editorLevel         `json:"levels"`
	Files  map[string]editorFile `json:"files"`
	Sheets []string              `json:"sheets"` // editable files a sheet sync would overwrite
}

func fileHash(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])[:16]
}

// editorLevels lists every *TILES.csv in the content root with its
// <STEM>MUSIC.csv when that file exists, TILES.csv first.
func (a *adminServer) editorLevels() ([]editorLevel, error) {
	entries, err := os.ReadDir(a.contentAbs)
	if err != nil {
		return nil, err
	}
	var levels []editorLevel
	for _, e := range entries {
		stem, ok := strings.CutSuffix(e.Name(), "TILES.csv")
		if !ok || e.IsDir() {
			continue
		}
		l := editorLevel{Tiles: e.Name()}
		if _, err := os.Stat(filepath.Join(a.contentAbs, stem+"MUSIC.csv")); err == nil {
			l.Music = stem + "MUSIC.csv"
		}
		levels = append(levels, l)
	}
	slices.SortFunc(levels, func(x, y editorLevel) int {
		if x.Tiles == "TILES.csv" {
			return -1
		}
		if y.Tiles == "TILES.csv" {
			return 1
		}
		return strings.Compare(x.Tiles, y.Tiles)
	})
	return levels, nil
}

// editableFiles is the set of file names a save may write.
func editableFiles(levels []editorLevel) map[string]bool {
	out := map[string]bool{}
	for _, l := range levels {
		out[l.Tiles] = true
		if l.Music != "" {
			out[l.Music] = true
		}
	}
	return out
}

func readCSVRows(path string) ([][]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	return r.ReadAll()
}

// loadEditorData gathers everything the editor page needs in one response.
func (a *adminServer) loadEditorData() (*editorData, error) {
	levels, err := a.editorLevels()
	if err != nil {
		return nil, err
	}
	d := &editorData{Levels: levels, Files: map[string]editorFile{}}
	for name := range editableFiles(levels) {
		b, err := os.ReadFile(filepath.Join(a.contentAbs, name))
		if err != nil {
			return nil, err
		}
		d.Files[name] = editorFile{Text: string(b), Hash: fileHash(b)}
	}

	rows, err := readCSVRows(filepath.Join(a.contentAbs, "definitions.csv"))
	if err != nil {
		return nil, fmt.Errorf("definitions.csv: %w", err)
	}
	if len(rows) > 0 {
		col := map[string]int{}
		for i, n := range rows[0] {
			col[n] = i
		}
		get := func(row []string, name string) string {
			if i, ok := col[name]; ok && i < len(row) {
				return row[i]
			}
			return ""
		}
		fsys := os.DirFS(a.contentAbs)
		for _, row := range rows[1:] {
			def := editorDef{
				ID:           get(row, "id"),
				Name:         get(row, "texture_name"),
				Transparency: get(row, "transparency") == "1",
				WalkThrough:  get(row, "walk_through") == "1",
				Wall:         get(row, "wall") == "1",
				Floor:        get(row, "floor") == "1",
				Door:         get(row, "door") == "1",
				Picture:      get(row, "picture") == "1",
				Portal:       get(row, "portal"),
			}
			// same preferred subdirs as game.ensureSymbolTextures
			wallDir := "walls"
			switch {
			case def.Picture:
				wallDir = "pictures"
			case def.Door || def.Portal != "":
				wallDir = "door"
			}
			def.WallTex = game.TexturePath(fsys, def.Name, wallDir)
			def.FlatTex = game.TexturePath(fsys, def.Name, "floors+ceilings")
			d.Defs = append(d.Defs, def)
		}
	}

	if rows, err := readCSVRows(filepath.Join(a.contentAbs, "MUSIC_DEFS.csv")); err == nil && len(rows) > 0 {
		for _, row := range rows[1:] {
			z := editorZone{ID: row[0]}
			if len(row) > 1 {
				z.File = row[1]
			}
			d.Zones = append(d.Zones, z)
		}
	}

	if a.db != nil {
		srcs, err := a.getSources()
		if err != nil {
			return nil, err
		}
		for name := range d.Files {
			if s := srcs[name]; s.SheetID != "" && slices.Contains(csvTargets, name) {
				d.Sheets = append(d.Sheets, name)
			}
		}
		slices.Sort(d.Sheets)
	}
	return d, nil
}

// saveEditorFiles writes files (name -> full CSV text) if every one is
// editable, unchanged on disk since the editor loaded it (base: name -> hash)
// and the result loads. It commits and hot-reloads, and returns the new
// hashes plus the commit SHA ("" when git is off or nothing changed).
func (a *adminServer) saveEditorFiles(user User, files, base map[string]string) (map[string]string, string, error) {
	if len(files) == 0 {
		return nil, "", fmt.Errorf("%w: nothing to save", errEditorBadFile)
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	levels, err := a.editorLevels()
	if err != nil {
		return nil, "", err
	}
	allowed := editableFiles(levels)
	newFiles := map[string][]byte{}
	var names []string
	for name, text := range files {
		if !allowed[name] {
			return nil, "", fmt.Errorf("%w: %q is not an editable level file", errEditorBadFile, name)
		}
		cur, err := os.ReadFile(filepath.Join(a.contentAbs, name))
		if err != nil {
			return nil, "", err
		}
		if fileHash(cur) != base[name] {
			return nil, "", fmt.Errorf("%w: %s changed on the server since you loaded it", errEditorConflict, name)
		}
		newFiles[name] = []byte(text)
		names = append(names, name)
	}
	slices.Sort(names)

	if err := a.validateWithNewCSVs(newFiles); err != nil {
		return nil, "", fmt.Errorf("%w: %v", errEditorInvalid, err)
	}
	if err := a.writeFiles(newFiles); err != nil {
		return nil, "", err
	}
	sha, gitErr := a.gitCommit(user, "editor: "+strings.Join(names, ", "))
	if err := a.engine.ReloadContent(); err != nil {
		return nil, sha, fmt.Errorf("written but reload failed: %v", err)
	}
	hashes := map[string]string{}
	for name, b := range newFiles {
		hashes[name] = fileHash(b)
	}
	return hashes, sha, gitErr
}

// ---- handlers ------------------------------------------------------------

func (a *adminServer) editorPage(w http.ResponseWriter, r *http.Request) {
	user, err := getUserBySessionCookie(a.db, r)
	if err != nil || !user.IsAdmin {
		http.Redirect(w, r, "../", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(editorHTML)
}

func (a *adminServer) editorDataHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireAdmin(w, r); !ok {
		return
	}
	d, err := a.loadEditorData()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (a *adminServer) editorSave(w http.ResponseWriter, r *http.Request) {
	user, ok := a.guardWrite(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
	var body struct {
		Files map[string]string `json:"files"`
		Base  map[string]string `json:"base"`
	}
	if err := readJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid json"})
		return
	}
	hashes, sha, err := a.saveEditorFiles(user, body.Files, body.Base)
	resp := map[string]any{"hashes": hashes, "revision": sha}
	switch {
	case errors.Is(err, errEditorConflict):
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: err.Error() + " — reload the editor (your edits would overwrite theirs)"})
	case errors.Is(err, errEditorBadFile):
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
	case errors.Is(err, errEditorInvalid):
		writeJSON(w, http.StatusUnprocessableEntity, ErrorResponse{Error: "rejected, nothing changed: " + err.Error()})
	case err != nil && hashes != nil: // only the commit failed
		resp["message"] = "saved and reloaded"
		resp["warning"] = "content is live but not committed: " + err.Error()
		writeJSON(w, http.StatusOK, resp)
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
	default:
		resp["message"] = "saved and reloaded"
		writeJSON(w, http.StatusOK, resp)
	}
}
