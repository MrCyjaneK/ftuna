package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mrcyjanek/ftuna/internal/build/deps"
	"github.com/mrcyjanek/ftuna/internal/build/recipe"
	"github.com/mrcyjanek/ftuna/internal/store/s3store"
)

const statusVersion = 1

const (
	stateBuilt    = "built"
	stateCurrent  = "current"
	stateFailed   = "failed"
	stateSkipped  = "skipped"
	statePending  = "pending"
	stateBuilding = "building"
)

func StatusKey(version string) string {
	return PublicRoot + version + "/status.json"
}

// Status is the document served at repo/ftuna-oss/<version>/status.json.
type Status struct {
	Version int            `json:"version"`
	SFOS    string         `json:"sfos"`
	Updated string         `json:"updated"`
	Summary StatusSummary  `json:"summary"`
	Recipes []StatusRecipe `json:"recipes"`
}

type StatusSummary struct {
	Recipes  int `json:"recipes"`
	Built    int `json:"built"`
	Current  int `json:"current"`
	Failed   int `json:"failed"`
	Skipped  int `json:"skipped"`
	Pending  int `json:"pending"`
	Building int `json:"building"`
}

type StatusRecipe struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	URL         string   `json:"url"`
	Path        string   `json:"path"`
	Commit      string   `json:"commit"`
	Arches      []string `json:"arches"`
	Repos       []string `json:"repos,omitempty"`
	Depends     []string `json:"depends,omitempty"`
	Description string   `json:"description"`
	Icon        string   `json:"icon,omitempty"`
	Screenshots []string `json:"screenshots,omitempty"`
	AI          string   `json:"ai"`
	Fingerprint string   `json:"fingerprint"`
	// Inputs is the patches and overlay checksum this status was planned from.
	Inputs    string            `json:"inputs,omitempty"`
	State     string            `json:"state"`
	ArchState map[string]string `json:"arch_state,omitempty"`
	// Error, Log, and FailedAt are kept for failed and skipped recipes.
	// Skipped means the fingerprint still matches a failure from an earlier run.
	// FailedArches is the architectures that failed. An empty list on a
	// failure recorded before per-arch builds means every architecture.
	Error           string              `json:"error,omitempty"`
	FailedAt        string              `json:"failed_at,omitempty"`
	FailedArches    []string            `json:"failed_arches,omitempty"`
	Log             string              `json:"log,omitempty"`
	RPMs            map[string][]RPMRec `json:"rpms,omitempty"`
	PublishedCommit string              `json:"published_commit,omitempty"`
}

// Fingerprint is the sha256 of this recipe's own inputs. Sections are
// length-prefixed: the recipe yaml, patch files, overlay files, the sfosbuild
// path, the arch argument, and the SFOS version. A present patches or overlay
// directory is part of the hash, because checkout treats an empty overlay
// differently from a missing one.
//
// Fingerprints is the hash prepareStatus stores. A recipe with no dependencies
// keeps Fingerprint unchanged. A recipe with dependencies also hashes those
// fingerprints, so a dependency change rebuilds it and every recipe behind it.
func Fingerprint(r recipe.Recipe, version string) (string, error) {
	body, err := os.ReadFile(r.File)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if err := writePart(h, "recipe", body); err != nil {
		return "", err
	}
	if err := writeFiles(h, "patches", r.Patches, true); err != nil {
		return "", err
	}
	if err := writeFiles(h, "overlay", r.Overlay, false); err != nil {
		return "", err
	}
	if err := writePart(h, "path", []byte(r.Path)); err != nil {
		return "", err
	}
	if err := writePart(h, "arch", []byte(recipe.ArchArg(r.Arches))); err != nil {
		return "", err
	}
	if err := writePart(h, "version", []byte(version)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// InputSum is the checksum of this recipe's patch files and overlay files.
// The manifest stores it beside the commit. Editing either one marks the
// published build dirty when the pinned git hash did not change. A recipe
// with no patch files and no overlay files hashes as empty.
func InputSum(r recipe.Recipe) (string, error) {
	_, patches, err := inputFiles(r.Patches, true)
	if err != nil {
		return "", err
	}
	_, overlay, err := inputFiles(r.Overlay, false)
	if err != nil {
		return "", err
	}
	if len(patches) == 0 && len(overlay) == 0 {
		return "", nil
	}
	h := sha256.New()
	if err := writeHashed(h, "patches", patches); err != nil {
		return "", err
	}
	if err := writeHashed(h, "overlay", overlay); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeHashed(w io.Writer, name string, files []hashedFile) error {
	if _, err := fmt.Fprintf(w, "%s\n%d\n", name, len(files)); err != nil {
		return err
	}
	for _, f := range files {
		body, err := os.ReadFile(f.abs)
		if err != nil {
			return err
		}
		if err := writePart(w, f.rel, body); err != nil {
			return err
		}
	}
	return nil
}

// Fingerprints returns the rebuild hash for each recipe. Dependencies are
// included only when a recipe lists them, so editing one recipe does not
// rebuild the rest of the tree.
func Fingerprints(recipes []recipe.Recipe, version string) (map[string]string, error) {
	local := map[string]string{}
	byID := map[string]recipe.Recipe{}
	for _, r := range recipes {
		fp, err := Fingerprint(r, version)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.ID, err)
		}
		local[r.ID] = fp
		byID[r.ID] = r
	}
	full := map[string]string{}
	visiting := map[string]bool{}
	var walk func(id string) (string, error)
	walk = func(id string) (string, error) {
		if fp, ok := full[id]; ok {
			return fp, nil
		}
		if visiting[id] {
			return "", fmt.Errorf("%s: dependency cycle", id)
		}
		visiting[id] = true
		r, ok := byID[id]
		if !ok {
			return "", fmt.Errorf("dependency %s is not a recipe", id)
		}
		if len(r.Depends) == 0 {
			full[id] = local[id]
			delete(visiting, id)
			return full[id], nil
		}
		h := sha256.New()
		if err := writePart(h, "self", []byte(local[id])); err != nil {
			return "", err
		}
		deps := append([]string{}, r.Depends...)
		sort.Strings(deps)
		for _, dep := range deps {
			depFP, err := walk(dep)
			if err != nil {
				return "", err
			}
			if err := writePart(h, dep, []byte(depFP)); err != nil {
				return "", err
			}
		}
		full[id] = hex.EncodeToString(h.Sum(nil))
		delete(visiting, id)
		return full[id], nil
	}
	for _, r := range recipes {
		if _, err := walk(r.ID); err != nil {
			return nil, err
		}
	}
	return full, nil
}

func writePart(w io.Writer, name string, body []byte) error {
	if _, err := fmt.Fprintf(w, "%s\n%d\n", name, len(body)); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

type hashedFile struct {
	abs string
	rel string
}

func writeFiles(w io.Writer, name, dir string, patchOnly bool) error {
	present, files, err := inputFiles(dir, patchOnly)
	if err != nil {
		return err
	}
	flag := "0"
	if present {
		flag = "1"
	}
	if err := writePart(w, name+"-present", []byte(flag)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "%s\n%d\n", name, len(files)); err != nil {
		return err
	}
	for _, f := range files {
		body, err := os.ReadFile(f.abs)
		if err != nil {
			return err
		}
		if err := writePart(w, f.rel, body); err != nil {
			return err
		}
	}
	return nil
}

func inputFiles(dir string, patchOnly bool) (bool, []hashedFile, error) {
	if dir == "" {
		return false, nil, nil
	}
	st, err := os.Stat(dir)
	if os.IsNotExist(err) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	if !st.IsDir() {
		return false, nil, fmt.Errorf("%s is not a directory", dir)
	}
	var out []hashedFile
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if patchOnly && !strings.HasSuffix(d.Name(), ".patch") {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		out = append(out, hashedFile{abs: path, rel: filepath.ToSlash(rel)})
		return nil
	})
	if err != nil {
		return false, nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return true, out, nil
}

// failureUnchanged reports whether prev is a recorded failure of fingerprint.
func failureUnchanged(prev StatusRecipe, fingerprint string) bool {
	if prev.Fingerprint != fingerprint {
		return false
	}
	return prev.State == stateFailed || prev.State == stateSkipped
}

// prepareStatus decides each recipe's state from the previous status file and
// the manifest. Recipes in the returned slice are the ones All should build.
// An unchanged failure is skipped and keeps its error, log, and failed_at.
// rebuildFailed queues that failure again, including when the manifest still
// has the last successful publish of the same commit.
func prepareStatus(recipes []recipe.Recipe, man Manifest, prev Status, version string, exists func(string) (bool, error), rebuildFailed bool) (Status, []recipe.Recipe, error) {
	prevByID := map[string]StatusRecipe{}
	for _, entry := range prev.Recipes {
		prevByID[entry.ID] = entry
	}
	doc := Status{
		Version: statusVersion,
		SFOS:    version,
		Recipes: make([]StatusRecipe, 0, len(recipes)),
	}
	fps, err := Fingerprints(recipes, version)
	if err != nil {
		return Status{}, nil, err
	}
	var build []recipe.Recipe
	for _, r := range recipes {
		fp := fps[r.ID]
		entry, err := statusEntry(r, fp)
		if err != nil {
			return Status{}, nil, fmt.Errorf("%s: %w", r.ID, err)
		}
		if old, ok := prevByID[r.ID]; ok && failureUnchanged(old, fp) {
			if !rebuildFailed {
				entry.State = stateSkipped
				entry.Error = old.Error
				entry.Log = old.Log
				entry.FailedAt = old.FailedAt
				entry.FailedArches = append([]string{}, old.FailedArches...)
				applyPublished(&entry, man)
				finishEntry(&doc, entry, man)
				continue
			}
			applyPublished(&entry, man)
			entry.State = statePending
			entry.FailedArches = append([]string{}, old.FailedArches...)
			finishEntry(&doc, entry, man)
			build = append(build, r)
			continue
		}
		need, err := NeedsBuild(r, man, version, false, exists)
		if err != nil {
			return Status{}, nil, err
		}
		// The manifest records the commit, the repos, and the patches and overlay
		// checksum. A recipe yaml or dependency edit keeps those the same, so
		// compare the fingerprint recorded when this recipe was last considered.
		if !need {
			if old, ok := prevByID[r.ID]; ok && old.Fingerprint != "" && old.Fingerprint != fp {
				need = true
			}
		}
		applyPublished(&entry, man)
		if !need {
			entry.State = stateCurrent
			finishEntry(&doc, entry, man)
			continue
		}
		entry.State = statePending
		finishEntry(&doc, entry, man)
		build = append(build, r)
	}
	doc.Summary = summarize(doc.Recipes)
	return doc, build, nil
}

func statusEntry(r recipe.Recipe, fp string) (StatusRecipe, error) {
	inputs, err := InputSum(r)
	if err != nil {
		return StatusRecipe{}, err
	}
	return StatusRecipe{
		ID:          r.ID,
		Name:        r.Name,
		URL:         r.URL,
		Path:        r.Path,
		Commit:      r.Commit,
		Arches:      append([]string{}, r.Arches...),
		Repos:       append([]string{}, r.Repos...),
		Depends:     append([]string{}, r.Depends...),
		Description: r.Description,
		Icon:        r.Icon,
		Screenshots: append([]string{}, r.Screenshots...),
		AI:          r.AI,
		Fingerprint: fp,
		Inputs:      inputs,
	}, nil
}

func applyPublished(entry *StatusRecipe, man Manifest) {
	rb, ok := man.Recipes[entry.ID]
	if !ok {
		return
	}
	entry.PublishedCommit = rb.Commit
	if len(rb.Arches) == 0 {
		return
	}
	rpms := map[string][]RPMRec{}
	for arch, ab := range rb.Arches {
		if len(ab.RPMs) == 0 {
			continue
		}
		recs := append([]RPMRec{}, ab.RPMs...)
		sort.Slice(recs, func(i, j int) bool { return recs[i].File < recs[j].File })
		rpms[arch] = recs
	}
	if len(rpms) > 0 {
		entry.RPMs = rpms
	}
}

func rpmsFromPlaced(placed map[string][]deps.RPM) map[string][]RPMRec {
	if len(placed) == 0 {
		return nil
	}
	out := map[string][]RPMRec{}
	for arch, rpms := range placed {
		var recs []RPMRec
		for _, rpm := range rpms {
			recs = append(recs, fromDeps(rpm))
		}
		sort.Slice(recs, func(i, j int) bool { return recs[i].File < recs[j].File })
		out[arch] = recs
	}
	return out
}

func noteFailure(doc *Status, i int, err error, buildLog string, arches []string, rb RecipeBuild) {
	log.Printf("fail %s: %v", doc.Recipes[i].ID, err)
	doc.Recipes[i].State = stateFailed
	doc.Recipes[i].Error = err.Error()
	doc.Recipes[i].Log = strings.ToValidUTF8(buildLog, "\uFFFD")
	doc.Recipes[i].FailedAt = time.Now().UTC().Format(time.RFC3339)
	doc.Recipes[i].FailedArches = mergeArchList(doc.Recipes[i].FailedArches, arches)
	setArchStates(&doc.Recipes[i], rb, nil, nil)
}

// noteWave records one architecture pass. The recipe is built when every
// architecture is in the manifest. A pass that leaves another architecture
// behind stays pending, and an earlier failure stays failed.
func noteWave(doc *Status, i int, r recipe.Recipe, placed map[string][]deps.RPM, built []string, done bool, rb RecipeBuild) {
	doc.Recipes[i].FailedArches = dropArchList(doc.Recipes[i].FailedArches, built)
	switch {
	case done && len(doc.Recipes[i].FailedArches) == 0:
		doc.Recipes[i].State = stateBuilt
		doc.Recipes[i].Error = ""
		doc.Recipes[i].Log = ""
		doc.Recipes[i].FailedAt = ""
	case len(doc.Recipes[i].FailedArches) > 0:
		doc.Recipes[i].State = stateFailed
	default:
		doc.Recipes[i].State = statePending
		doc.Recipes[i].Error = ""
		doc.Recipes[i].Log = ""
		doc.Recipes[i].FailedAt = ""
	}
	doc.Recipes[i].PublishedCommit = r.Commit
	merged := doc.Recipes[i].RPMs
	if merged == nil {
		merged = map[string][]RPMRec{}
	}
	for arch, recs := range rpmsFromPlaced(placed) {
		merged[arch] = recs
	}
	doc.Recipes[i].RPMs = merged
	setArchStates(&doc.Recipes[i], rb, nil, built)
}

func finishEntry(doc *Status, entry StatusRecipe, man Manifest) {
	setArchStates(&entry, recipeBuild(man, entry.ID), nil, nil)
	doc.Recipes = append(doc.Recipes, entry)
}

func recipeBuild(man Manifest, id string) RecipeBuild {
	if man.Recipes == nil {
		return RecipeBuild{}
	}
	return man.Recipes[id]
}

func setArchStates(entry *StatusRecipe, rb RecipeBuild, building, justBuilt []string) {
	if len(entry.Arches) == 0 {
		entry.ArchState = nil
		return
	}
	buildingSet := archSet(building)
	builtSet := archSet(justBuilt)
	failedSet := archSet(entry.FailedArches)
	everyArch := len(entry.FailedArches) == 0 && (entry.State == stateFailed || entry.State == stateSkipped)
	out := make(map[string]string, len(entry.Arches))
	for _, arch := range entry.Arches {
		if arch == "" {
			continue
		}
		switch {
		case buildingSet[arch]:
			out[arch] = stateBuilding
		case builtSet[arch]:
			out[arch] = stateBuilt
		case entry.State == stateSkipped && (everyArch || failedSet[arch]):
			out[arch] = stateSkipped
		case (entry.State == stateFailed || entry.State == stateBuilding) && (failedSet[arch] || everyArch):
			out[arch] = stateFailed
		case entry.State == stateBuilt:
			out[arch] = stateBuilt
		case entry.State == stateCurrent || archRecorded(entry, rb, arch):
			out[arch] = stateCurrent
		default:
			out[arch] = statePending
		}
	}
	if len(out) == 0 {
		entry.ArchState = nil
		return
	}
	entry.ArchState = out
}

func archSet(arches []string) map[string]bool {
	out := map[string]bool{}
	for _, arch := range arches {
		if arch != "" {
			out[arch] = true
		}
	}
	return out
}

func archRecorded(entry *StatusRecipe, rb RecipeBuild, arch string) bool {
	if entry.Commit == "" || rb.Commit != entry.Commit || rb.Inputs != entry.Inputs || !sameStrings(rb.Repos, entry.Repos) {
		return false
	}
	ab, ok := rb.Arches[arch]
	if !ok || len(ab.RPMs) == 0 {
		return false
	}
	return ab.Commit == "" || ab.Commit == entry.Commit
}

func summarize(recipes []StatusRecipe) StatusSummary {
	var s StatusSummary
	s.Recipes = len(recipes)
	for _, r := range recipes {
		switch r.State {
		case stateBuilt:
			s.Built++
		case stateCurrent:
			s.Current++
		case stateFailed:
			s.Failed++
		case stateSkipped:
			s.Skipped++
		case statePending:
			s.Pending++
		case stateBuilding:
			s.Building++
		}
	}
	return s
}

func loadStatus(ctx context.Context, store *s3store.Store, version string) (Status, error) {
	body, ok, err := store.GetIfExists(ctx, StatusKey(version))
	if err != nil {
		return Status{}, err
	}
	if !ok {
		return Status{Recipes: []StatusRecipe{}}, nil
	}
	var doc Status
	if err := json.Unmarshal(body, &doc); err != nil {
		return Status{}, fmt.Errorf("status %s: %w", version, err)
	}
	if doc.Recipes == nil {
		doc.Recipes = []StatusRecipe{}
	}
	return doc, nil
}

func putStatus(ctx context.Context, store *s3store.Store, version string, doc *Status) error {
	doc.Version = statusVersion
	doc.SFOS = version
	doc.Updated = time.Now().UTC().Format(time.RFC3339)
	doc.Summary = summarize(doc.Recipes)
	if doc.Recipes == nil {
		doc.Recipes = []StatusRecipe{}
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	_, err = store.PutBytes(ctx, StatusKey(version), "application/json", raw, nil)
	return err
}
