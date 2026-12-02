package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/mrcyjanek/ftuna/internal/build/checkout"
	"github.com/mrcyjanek/ftuna/internal/build/deps"
	"github.com/mrcyjanek/ftuna/internal/build/recipe"
	"github.com/mrcyjanek/ftuna/internal/build/rpmmd"
	"github.com/mrcyjanek/ftuna/internal/build/sfosbuild"
	"github.com/mrcyjanek/ftuna/internal/build/sign"
	"github.com/mrcyjanek/ftuna/internal/scratch"
	"github.com/mrcyjanek/ftuna/internal/store/s3store"
)

// All builds every recipe for one Sailfish OS version.
// aarch64 is built and published for every recipe before armv7hl and i486.
// arches limits this run to those architectures. An empty list builds every
// architecture the recipes list, aarch64 first.
func All(ctx context.Context, store *s3store.Store, version string, rebuildFailed bool, arches []string) error {
	if err := RequireEnabled(ctx, store, version); err != nil {
		return err
	}
	recipesRoot, err := recipe.Root()
	if err != nil {
		return err
	}
	recipes, err := recipe.Discover(recipesRoot)
	if err != nil {
		return err
	}
	if len(recipes) == 0 {
		return fmt.Errorf("no recipes in %s", recipesRoot)
	}
	man, err := loadManifest(ctx, store, version)
	if err != nil {
		return err
	}
	prev, err := loadStatus(ctx, store, version)
	if err != nil {
		return err
	}
	exists := headExists(ctx, store)
	doc, build, err := prepareStatus(recipes, man, prev, version, exists, rebuildFailed)
	if err != nil {
		return err
	}
	wasFailure := map[string]bool{}
	failedArches := map[string][]string{}
	if rebuildFailed {
		for _, entry := range prev.Recipes {
			if entry.State == stateFailed || entry.State == stateSkipped {
				wasFailure[entry.ID] = true
				failedArches[entry.ID] = append([]string{}, entry.FailedArches...)
			}
		}
	}
	for _, entry := range doc.Recipes {
		switch entry.State {
		case stateSkipped:
			log.Printf("skip %s unchanged failure", entry.ID)
		case stateCurrent:
			log.Printf("skip %s", entry.ID)
		case statePending:
			if wasFailure[entry.ID] {
				log.Printf("rebuild %s previous failure", entry.ID)
			}
		}
	}
	log.Printf("status https://repo-oss.ftuna.eu/%s/status.json", version)
	if err := putStatus(ctx, store, version, &doc); err != nil {
		return err
	}
	removed := Removed(recipes, man)
	if err := knownArchList(arches); err != nil {
		return err
	}
	waves := buildWaves(unionArches(recipes), arches)
	var runList []string
	for _, wave := range waves {
		runList = append(runList, wave...)
	}
	runArches := withSource(runList)
	ready, err := RepoReady(version, runArches, exists)
	if err != nil {
		return err
	}
	rewrite := map[string]bool{}
	for _, arch := range runArches {
		body, ok, err := store.GetIfExists(ctx, ArchPrefix(version, arch)+"repodata/repomd.xml")
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if !PhoneReadableMetadata(body) {
			log.Printf("%s %s metadata is zstd; rebuilding so the phone can read it", version, arch)
			ready = false
			rewrite[arch] = true
		}
		if rpmmd.ListsSQLite(body) {
			log.Printf("%s %s metadata includes sqlite; rewriting gzip xml", version, arch)
			ready = false
			rewrite[arch] = true
		}
	}
	entity, err := sign.EntityFromEnv()
	if err != nil {
		return err
	}
	keyOK, err := signingKeyCurrent(ctx, store, entity)
	if err != nil {
		return err
	}
	if !keyOK {
		for _, arch := range runArches {
			rewrite[arch] = true
		}
		ready = false
	}
	// A recipe is forced when its inputs changed but the published RPMs still
	// match this commit. A retry of a failure that did not record which
	// architecture failed rebuilds every architecture. Either one has to
	// stamp the architectures it did not build yet, or the next run would
	// treat the old RPMs as current.
	forceFresh := map[string]bool{}
	for _, r := range build {
		if wasFailure[r.ID] {
			continue
		}
		need, err := NeedsBuild(r, man, version, false, exists)
		if err != nil {
			return err
		}
		if !need {
			forceFresh[r.ID] = true
		}
	}
	workLeft, err := runHasWork(build, waves, man, version, exists, forceFresh, wasFailure, failedArches)
	if err != nil {
		return err
	}
	if !workLeft && len(removed) == 0 && ready {
		log.Printf("already built %s", version)
		return publishOSSInfo(ctx, store, recipesRoot, version, recipes, man)
	}
	oldArches := manifestArches(man)
	before := map[string]map[string]bool{}
	for _, arch := range runArches {
		before[arch] = archFiles(man, arch)
	}
	work, err := os.MkdirTemp("", "ftuna-build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	repoRoot := filepath.Join(work, "repo")
	local := map[string]map[string]string{}
	index := map[string]int{}
	for i := range doc.Recipes {
		index[doc.Recipes[i].ID] = i
	}
	ordered, err := recipe.Order(recipes)
	if err != nil {
		return err
	}
	buildSet := map[string]bool{}
	for _, r := range build {
		buildSet[r.ID] = true
	}
	builtArches := map[string]map[string]bool{}
	for _, wave := range waves {
		if len(wave) == 0 {
			continue
		}
		log.Printf("build %s", strings.Join(wave, ","))
		// A dependency counts as published for this wave once its RPMs for
		// these architectures are available. A failure in an earlier wave
		// does not publish it, so dependents wait.
		published := map[string]bool{}
		for _, entry := range doc.Recipes {
			if entry.State == stateCurrent {
				published[entry.ID] = true
			}
		}
		for _, r := range ordered {
			if !buildSet[r.ID] {
				continue
			}
			mode := modeMissing
			failed := []string(nil)
			if forceFresh[r.ID] {
				mode = modeForce
			} else if wasFailure[r.ID] {
				mode = modeRetry
				failed = failedArches[r.ID]
			}
			targets, err := waveTargets(r, wave, man, version, exists, mode, failed, sameStrings(wave, leadWave(waves, r.Arches)))
			if err != nil {
				return err
			}
			i := index[r.ID]
			if len(targets) == 0 {
				published[r.ID] = true
				continue
			}
			if dep := unmetDependency(r, published); dep != "" {
				noteFailure(&doc, i, fmt.Errorf("dependency %s is not built", dep), "", targets, man.Recipes[r.ID])
				if err := putStatus(ctx, store, version, &doc); err != nil {
					return err
				}
				continue
			}
			doc.Recipes[i].State = stateBuilding
			setArchStates(&doc.Recipes[i], man.Recipes[r.ID], targets, nil)
			if err := putStatus(ctx, store, version, &doc); err != nil {
				return err
			}
			info, buildLog, err := buildAndQuery(ctx, r, version, work, targets)
			if err != nil {
				noteFailure(&doc, i, err, buildLog, targets, man.Recipes[r.ID])
				if err := putStatus(ctx, store, version, &doc); err != nil {
					return err
				}
				continue
			}
			placed, err := placeBuilt(filepath.Join(work, "rpms"), info, r.ID, targets, repoRoot)
			if err != nil {
				noteFailure(&doc, i, err, buildLog, targets, man.Recipes[r.ID])
				if err := putStatus(ctx, store, version, &doc); err != nil {
					return err
				}
				continue
			}
			// Stamp architectures this pass did not build when the published
			// recipe is no longer the one we want. Otherwise a new aarch64
			// commit would leave armv7hl looking current.
			prevBuild := man.Recipes[r.ID]
			sum, err := InputSum(r)
			if err != nil {
				return err
			}
			stamp := forceFresh[r.ID] || (wasFailure[r.ID] && len(failedArches[r.ID]) == 0)
			// A patch or overlay edit keeps the git commit. Stamp the
			// architectures this pass did not build, or the new checksum
			// would make those older RPMs look current.
			if prevBuild.Commit != r.Commit || prevBuild.Inputs != sum || !sameStrings(prevBuild.Repos, r.Repos) {
				stamp = true
			}
			if err := setRecipe(&man, r, placed, openArches(r, placed, builtArches[r.ID], stamp)); err != nil {
				return err
			}
			if builtArches[r.ID] == nil {
				builtArches[r.ID] = map[string]bool{}
			}
			for arch := range placed {
				builtArches[r.ID][arch] = true
			}
			for arch, rpms := range placed {
				if local[arch] == nil {
					local[arch] = map[string]string{}
				}
				for _, rpm := range rpms {
					href := filepath.ToSlash(rpm.File)
					local[arch][href] = filepath.Join(repoRoot, arch, filepath.FromSlash(href))
				}
			}
			done, err := manifestComplete(r, man)
			if err != nil {
				return err
			}
			noteWave(&doc, i, r, placed, targets, done, man.Recipes[r.ID])
			published[r.ID] = true
			log.Printf("publish %s %s", r.ID, strings.Join(targets, ","))
			if err := publishSnapshot(ctx, store, entity, version, work, recipesRoot, recipes, &man, before, local, rewrite, runArches, &doc); err != nil {
				return err
			}
		}
	}
	for _, name := range removed {
		// A run that asks for every architecture drops the recipe. A run
		// limited to some architectures only drops those, so the next run
		// can still delete the RPMs it publishes.
		if len(arches) == 0 {
			delete(man.Recipes, name)
			continue
		}
		rb, ok := man.Recipes[name]
		if !ok {
			continue
		}
		for _, arch := range runArches {
			delete(rb.Arches, arch)
		}
		if len(rb.Arches) == 0 {
			delete(man.Recipes, name)
		} else {
			man.Recipes[name] = rb
		}
	}
	if err := publishSnapshot(ctx, store, entity, version, work, recipesRoot, recipes, &man, before, local, rewrite, runArches, &doc); err != nil {
		return err
	}
	scope := map[string]bool{}
	for _, arch := range runArches {
		scope[arch] = true
	}
	full := map[string]bool{}
	for _, arch := range withSource(unionArches(recipes)) {
		full[arch] = true
	}
	for _, arch := range oldArches {
		if full[arch] {
			continue
		}
		if !scope[arch] && len(arches) != 0 {
			continue
		}
		if err := deletePrefix(ctx, store, ArchPrefix(version, arch)); err != nil {
			return err
		}
	}
	return nil
}

func runHasWork(build []recipe.Recipe, waves [][]string, man Manifest, version string, exists func(string) (bool, error), forceFresh, retry map[string]bool, failedArches map[string][]string) (bool, error) {
	for _, r := range build {
		mode := modeMissing
		var failed []string
		if forceFresh[r.ID] {
			mode = modeForce
		} else if retry[r.ID] {
			mode = modeRetry
			failed = failedArches[r.ID]
		}
		for _, wave := range waves {
			targets, err := waveTargets(r, wave, man, version, exists, mode, failed, sameStrings(wave, leadWave(waves, r.Arches)))
			if err != nil {
				return false, err
			}
			if len(targets) > 0 {
				return true, nil
			}
		}
	}
	return false, nil
}

// publishSnapshot writes the arches that changed, the signing key when its
// armor differs from the object already stored, and the manifest. A later
// run can skip recipes whose RPMs are already recorded there.
func publishSnapshot(ctx context.Context, store *s3store.Store, entity *openpgp.Entity, version, work, recipesRoot string, recipes []recipe.Recipe, man *Manifest, before map[string]map[string]bool, local map[string]map[string]string, rewrite map[string]bool, arches []string, doc *Status) error {
	for _, arch := range arches {
		want := archFiles(*man, arch)
		if len(want) == 0 {
			log.Printf("%s %s has no rpms", version, arch)
			continue
		}
		changed := rewrite[arch] || len(local[arch]) > 0 || !sameFiles(before[arch], want)
		if !changed {
			ok, err := archPublished(ctx, store, version, arch)
			if err != nil {
				return err
			}
			if ok {
				continue
			}
		}
		if err := publishArch(ctx, store, entity, version, arch, work, want, before[arch], local[arch]); err != nil {
			return err
		}
		before[arch] = want
		local[arch] = map[string]string{}
		rewrite[arch] = false
	}
	if err := publishKey(ctx, store, entity); err != nil {
		return err
	}
	if err := putManifest(ctx, store, version, *man); err != nil {
		return err
	}
	if err := putStatus(ctx, store, version, doc); err != nil {
		return err
	}
	return publishOSSInfo(ctx, store, recipesRoot, version, recipes, *man)
}

func signingKeyCurrent(ctx context.Context, store *s3store.Store, entity *openpgp.Entity) (bool, error) {
	pub, err := sign.PublicArmor(entity)
	if err != nil {
		return false, err
	}
	body, ok, err := store.GetIfExists(ctx, PublicKey)
	if err != nil {
		return false, err
	}
	return ok && string(body) == pub, nil
}

func publishKey(ctx context.Context, store *s3store.Store, entity *openpgp.Entity) error {
	ok, err := signingKeyCurrent(ctx, store, entity)
	if err != nil || ok {
		return err
	}
	pub, err := sign.PublicArmor(entity)
	if err != nil {
		return err
	}
	log.Printf("key https://repo-oss.ftuna.eu/ftuna-oss.key")
	_, err = store.PutBytes(ctx, PublicKey, "application/pgp-keys", []byte(pub), nil)
	return err
}

func One(ctx context.Context, version, yamlPath, id string) error {
	if err := scratch.CheckName(id); err != nil {
		return err
	}
	if _, err := scratch.LoadToken(); err != nil {
		return fmt.Errorf("%w; run ftuna scratch register", err)
	}
	r, err := recipe.Load(yamlPath)
	if err != nil {
		return err
	}
	recipesRoot, err := recipe.Root()
	if err != nil {
		return err
	}
	recipesRoot, err = filepath.Abs(recipesRoot)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "ftuna-one-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	repoRoot := filepath.Join(work, "repo")
	info, _, err := buildAndQuery(ctx, r, version, work, r.Arches)
	if err != nil {
		return fmt.Errorf("%s: %w", r.ID, err)
	}
	byArch, err := placeBuilt(filepath.Join(work, "rpms"), info, r.ID, r.Arches, repoRoot)
	if err != nil {
		return fmt.Errorf("%s: %w", r.ID, err)
	}
	for _, arch := range withSource(r.Arches) {
		if len(byArch[arch]) == 0 {
			continue
		}
		if err := rpmmd.Write(filepath.Join(repoRoot, arch)); err != nil {
			return err
		}
	}
	token, err := scratch.LoadToken()
	if err != nil {
		return fmt.Errorf("%w; run ftuna scratch register", err)
	}
	account, err := scratch.Account(token)
	if err != nil {
		return err
	}
	if err := writeScratchInfo(recipesRoot, repoRoot, account, id, r, byArch); err != nil {
		return err
	}
	if err := checkScratchTree(repoRoot); err != nil {
		return err
	}
	repo, err := scratch.Publish(ctx, scratch.BaseURL(), token, repoRoot, id)
	if err != nil {
		return err
	}
	log.Printf("scratch %s%s", scratch.BaseURL(), repo)
	return nil
}

func buildAndQuery(ctx context.Context, r recipe.Recipe, version, work string, arches []string) ([]deps.RPM, string, error) {
	// Basename becomes the sfosbuild image name. A shared "src" would let the next
	// recipe rebuild that image and drop libraries compiled by image hooks.
	// The tree stays in the cache; Prepare resets it instead of cloning again.
	src, err := checkout.CacheDir(r.ID)
	if err != nil {
		return nil, "", err
	}
	if err := checkout.Prepare(ctx, r.URL, r.Commit, r.Patches, r.Overlay, src); err != nil {
		return nil, "", err
	}
	if len(r.Repos) > 0 {
		log.Printf("repos %s", strings.Join(r.Repos, " "))
		if err := recipe.InstallRepos(src, r.Repos); err != nil {
			return nil, "", err
		}
		if err := checkout.CommitPath(ctx, src, ".sfosbuild/image/00-ftuna-repos.sh", "ftuna repos"); err != nil {
			return nil, "", err
		}
	}
	out := filepath.Join(work, "rpms")
	if err := os.RemoveAll(out); err != nil {
		return nil, "", err
	}
	if r.Network {
		log.Printf("sfosbuild --network --source --stamp %s %s %s %s", version, recipe.ArchArg(arches), r.ID, r.Path)
	} else {
		log.Printf("sfosbuild --source --stamp %s %s %s %s", version, recipe.ArchArg(arches), r.ID, r.Path)
	}
	buildLog, err := sfosbuild.Run(ctx, version, recipe.ArchArg(arches), src, out, r.Path, r.Commit, r.Network)
	if err != nil {
		return nil, buildLog, err
	}
	paths, err := listRPMs(out)
	if err != nil {
		return nil, buildLog, err
	}
	outRPMs := make([]deps.RPM, 0, len(paths))
	for _, path := range paths {
		rpm, err := rpmmd.Read(path)
		if err != nil {
			return nil, buildLog, err
		}
		outRPMs = append(outRPMs, rpm)
	}
	return outRPMs, buildLog, nil
}

// unmetDependency is the first dependency that is not already published.
func unmetDependency(r recipe.Recipe, ready map[string]bool) string {
	for _, dep := range r.Depends {
		if !ready[dep] {
			return dep
		}
	}
	return ""
}

func headExists(ctx context.Context, store *s3store.Store) func(string) (bool, error) {
	return func(key string) (bool, error) {
		_, ok, err := store.Head(ctx, key)
		return ok, err
	}
}

func loadManifest(ctx context.Context, store *s3store.Store, version string) (Manifest, error) {
	body, ok, err := store.GetIfExists(ctx, ManifestKey(version))
	if err != nil {
		return Manifest{}, err
	}
	if !ok {
		return emptyManifest(), nil
	}
	var man Manifest
	if err := json.Unmarshal(body, &man); err != nil {
		return Manifest{}, fmt.Errorf("manifest %s: %w", version, err)
	}
	if man.Recipes == nil {
		man.Recipes = map[string]RecipeBuild{}
	}
	return man, nil
}

func putManifest(ctx context.Context, store *s3store.Store, version string, man Manifest) error {
	if man.Recipes == nil {
		man.Recipes = map[string]RecipeBuild{}
	}
	raw, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	_, err = store.PutBytes(ctx, ManifestKey(version), "application/json", raw, nil)
	return err
}

// setRecipe merges the architectures this pass built. open lists
// architectures whose previously published RPMs must not count as current;
// their commit is set to stale. A new recipe commit leaves older
// architectures stamped with the commit they were built from.
func setRecipe(man *Manifest, r recipe.Recipe, byArch map[string][]deps.RPM, open []string) error {
	sum, err := InputSum(r)
	if err != nil {
		return err
	}
	if man.Recipes == nil {
		man.Recipes = map[string]RecipeBuild{}
	}
	prev := man.Recipes[r.ID]
	rb := RecipeBuild{Commit: r.Commit, Inputs: sum, Repos: append([]string{}, r.Repos...), Arches: map[string]ArchBuild{}}
	for arch, ab := range prev.Arches {
		rb.Arches[arch] = ab
	}
	if len(open) > 0 {
		openSet := map[string]bool{}
		for _, arch := range open {
			openSet[arch] = true
		}
		for arch, ab := range rb.Arches {
			if _, replaced := byArch[arch]; replaced || !openSet[arch] {
				continue
			}
			ab.Commit = staleCommit
			rb.Arches[arch] = ab
		}
	} else if prev.Commit != "" && prev.Commit != r.Commit {
		for arch, ab := range rb.Arches {
			if _, replaced := byArch[arch]; replaced {
				continue
			}
			if ab.Commit == "" || ab.Commit == prev.Commit {
				ab.Commit = prev.Commit
				rb.Arches[arch] = ab
			}
		}
	}
	for _, arch := range archNames(byArch) {
		var recs []RPMRec
		for _, rpm := range byArch[arch] {
			recs = append(recs, fromDeps(rpm))
		}
		sort.Slice(recs, func(i, j int) bool { return recs[i].File < recs[j].File })
		rb.Arches[arch] = ArchBuild{Commit: r.Commit, RPMs: recs}
	}
	man.Recipes[r.ID] = rb
	return nil
}

func archNames(byArch map[string][]deps.RPM) []string {
	out := make([]string, 0, len(byArch))
	for arch := range byArch {
		out = append(out, arch)
	}
	sort.Strings(out)
	return out
}

func archFiles(man Manifest, arch string) map[string]bool {
	out := map[string]bool{}
	for _, rb := range man.Recipes {
		for _, rpm := range rb.Arches[arch].RPMs {
			if rpm.File != "" {
				out[filepath.ToSlash(rpm.File)] = true
			}
		}
	}
	return out
}

func sameFiles(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for name := range a {
		if !b[name] {
			return false
		}
	}
	return true
}

func archPublished(ctx context.Context, store *s3store.Store, version, arch string) (bool, error) {
	prefix := ArchPrefix(version, arch)
	for _, rel := range []string{"repodata/repomd.xml", "repodata/repomd.xml.asc", "repomd.xml.asc"} {
		_, ok, err := store.Head(ctx, prefix+rel)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

func publishArch(ctx context.Context, store *s3store.Store, entity *openpgp.Entity, version, arch, work string, want, old map[string]bool, local map[string]string) error {
	log.Printf("repodata %s %s", version, arch)
	cache, err := rpmmd.CacheDir(version, arch)
	if err != nil {
		return err
	}
	pkgs, err := assemblePackages(ctx, store, version, arch, work, cache, want, local)
	if err != nil {
		return err
	}
	if err := rpmmd.Prune(cache, want); err != nil {
		return err
	}
	meta := filepath.Join(work, "meta-"+arch)
	if err := os.MkdirAll(meta, 0o755); err != nil {
		return err
	}
	if err := rpmmd.WritePackages(meta, pkgs); err != nil {
		return err
	}
	repomd := filepath.Join(meta, "repodata", "repomd.xml")
	body, err := os.ReadFile(repomd)
	if err != nil {
		return err
	}
	sig, err := sign.Sign(entity, body)
	if err != nil {
		return err
	}
	if err := os.WriteFile(repomd+".asc", []byte(sig), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(meta, "repomd.xml.asc"), []byte(sig), 0o644); err != nil {
		return err
	}
	prefix := ArchPrefix(version, arch)
	uploaded := map[string]bool{}
	for href, path := range local {
		key := prefix + href
		if _, err := store.PutFile(ctx, key, contentType(path), path, nil); err != nil {
			return err
		}
		uploaded[key] = true
	}
	if err := uploadDir(ctx, store, prefix, meta, uploaded); err != nil {
		return err
	}
	for href := range old {
		if want[href] {
			continue
		}
		if err := store.Delete(ctx, prefix+href); err != nil {
			return err
		}
	}
	keys, err := store.List(ctx, prefix+"repodata/")
	if err != nil {
		return err
	}
	for _, key := range keys {
		if uploaded[key] {
			continue
		}
		if err := store.Delete(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

func assemblePackages(ctx context.Context, store *s3store.Store, version, arch, work, cache string, want map[string]bool, local map[string]string) ([]rpmmd.Package, error) {
	var pkgs []rpmmd.Package
	var missing []string
	for href := range want {
		if path, ok := local[href]; ok {
			pkg, err := rpmmd.Inspect(path, href)
			if err != nil {
				return nil, err
			}
			if err := rpmmd.SavePackage(cache, pkg); err != nil {
				return nil, err
			}
			pkgs = append(pkgs, pkg)
			continue
		}
		pkg, ok, err := rpmmd.LoadPackage(cache, href)
		if err != nil {
			return nil, err
		}
		if ok {
			pkgs = append(pkgs, pkg)
			continue
		}
		missing = append(missing, href)
	}
	if len(missing) == 0 {
		return pkgs, nil
	}
	fromXML, err := packagesFromRepo(ctx, store, version, arch)
	if err != nil {
		return nil, err
	}
	var still []string
	for _, href := range missing {
		pkg, ok := fromXML[href]
		if !ok {
			still = append(still, href)
			continue
		}
		if err := rpmmd.SavePackage(cache, pkg); err != nil {
			return nil, err
		}
		pkgs = append(pkgs, pkg)
	}
	if len(still) == 0 {
		return pkgs, nil
	}
	log.Printf("%s %s reading %d rpms", version, arch, len(still))
	dir := filepath.Join(work, "fetch-"+arch)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	prefix := ArchPrefix(version, arch)
	for _, href := range still {
		dest := filepath.Join(dir, strings.ReplaceAll(href, "/", "_"))
		if err := store.GetFile(ctx, prefix+href, dest); err != nil {
			return nil, err
		}
		pkg, err := rpmmd.Inspect(dest, href)
		if err != nil {
			return nil, err
		}
		if err := rpmmd.SavePackage(cache, pkg); err != nil {
			return nil, err
		}
		pkgs = append(pkgs, pkg)
	}
	return pkgs, nil
}

func packagesFromRepo(ctx context.Context, store *s3store.Store, version, arch string) (map[string]rpmmd.Package, error) {
	prefix := ArchPrefix(version, arch)
	body, ok, err := store.GetIfExists(ctx, prefix+"repodata/repomd.xml")
	if err != nil || !ok {
		return nil, err
	}
	primary, lists, other, err := rpmmd.GzipHrefs(body)
	if err != nil {
		return nil, nil
	}
	log.Printf("%s %s metadata from published repodata", version, arch)
	plain := make([][]byte, 3)
	for i, href := range []string{primary, lists, other} {
		raw, err := store.Get(ctx, prefix+href)
		if err != nil {
			return nil, err
		}
		plain[i], err = rpmmd.Gunzip(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", href, err)
		}
	}
	return rpmmd.Split(plain[0], plain[1], plain[2])
}

func placeBuilt(outDir string, info []deps.RPM, recipeName string, arches []string, repoRoot string) (map[string][]deps.RPM, error) {
	want := map[string]bool{}
	for _, arch := range arches {
		want[arch] = true
		if err := os.MkdirAll(filepath.Join(repoRoot, arch), 0o755); err != nil {
			return nil, err
		}
	}
	got := map[string][]deps.RPM{}
	for _, rpm := range info {
		arch, err := ArchOf(rpm.File)
		if err != nil {
			return nil, err
		}
		srcPath := filepath.Join(outDir, filepath.Base(rpm.File))
		if _, err := os.Stat(srcPath); err != nil {
			return nil, fmt.Errorf("rpm %s: %w", rpm.File, err)
		}
		rel := recipeName + "/" + filepath.Base(rpm.File)
		placed := rpm
		placed.File = rel
		// A source RPM is built once per package. It lives in the src
		// repository, not beside the binaries a phone installs.
		if arch == "src" {
			if err := copyFile(srcPath, filepath.Join(repoRoot, "src", filepath.FromSlash(rel))); err != nil {
				return nil, err
			}
			got["src"] = append(got["src"], placed)
			continue
		}
		targets := []string{arch}
		if arch == "noarch" {
			targets = arches
		} else if !want[arch] {
			return nil, fmt.Errorf("unexpected arch %s in %s", arch, rpm.File)
		}
		for _, arch := range targets {
			if err := copyFile(srcPath, filepath.Join(repoRoot, arch, filepath.FromSlash(rel))); err != nil {
				return nil, err
			}
			got[arch] = append(got[arch], placed)
		}
	}
	for _, arch := range arches {
		if len(got[arch]) == 0 {
			return nil, fmt.Errorf("no rpms for %s", arch)
		}
	}
	if len(got["src"]) == 0 {
		return nil, fmt.Errorf("no source rpm")
	}
	return got, nil
}

func listRPMs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".rpm") {
			continue
		}
		out = append(out, filepath.Join(dir, e.Name()))
	}
	sort.Strings(out)
	if len(out) == 0 {
		return nil, fmt.Errorf("no rpms in %s", dir)
	}
	return out, nil
}

func uploadDir(ctx context.Context, store *s3store.Store, prefix, dir string, uploaded map[string]bool) error {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return err
	}
	sort.Slice(files, func(i, j int) bool {
		ri, rj := rank(files[i]), rank(files[j])
		if ri != rj {
			return ri < rj
		}
		return files[i] < files[j]
	})
	for _, path := range files {
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		key := prefix + filepath.ToSlash(rel)
		if _, err := store.PutFile(ctx, key, contentType(path), path, nil); err != nil {
			return err
		}
		uploaded[key] = true
	}
	return nil
}

func deletePrefix(ctx context.Context, store *s3store.Store, prefix string) error {
	keys, err := store.List(ctx, prefix)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err := store.Delete(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

func rank(path string) int {
	slash := filepath.ToSlash(path)
	if strings.HasSuffix(slash, "repomd.xml.asc") {
		return 2
	}
	if strings.Contains(slash, "repodata/") {
		return 1
	}
	return 0
}

func contentType(path string) string {
	switch {
	case strings.HasSuffix(path, ".rpm"):
		return "application/x-rpm"
	case strings.HasSuffix(path, ".asc"):
		return "application/pgp-signature"
	case strings.HasSuffix(path, ".gz"):
		return "application/gzip"
	case strings.HasSuffix(path, ".xml"):
		return "text/xml"
	case strings.HasSuffix(path, ".json"):
		return "application/json"
	default:
		return "application/octet-stream"
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

var (
	scratchSeg  = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)
	scratchMeta = regexp.MustCompile(`^[0-9a-fA-F]+-(primary|filelists|other)\.xml\.gz$`)
)

func checkScratchTree(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("scratch: symlink %s", path)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !scratchPathOK(rel) {
			return fmt.Errorf("scratch: %s is not allowed in the archive", rel)
		}
		return nil
	})
}

func scratchPathOK(name string) bool {
	if name == "info.json.xz" {
		return true
	}
	parts := strings.Split(name, "/")
	switch parts[0] {
	case "aarch64", "armv7hl", "i486", "src":
	default:
		return false
	}
	if len(parts) < 2 {
		return false
	}
	if parts[1] == "repodata" {
		if len(parts) != 3 {
			return false
		}
		file := parts[2]
		if file == "repomd.xml" || file == "repomd.xml.asc" {
			return true
		}
		return scratchMeta.MatchString(file)
	}
	if !strings.HasSuffix(name, ".rpm") || !scratchSeg.MatchString(parts[len(parts)-1]) {
		return false
	}
	for _, part := range parts[1 : len(parts)-1] {
		if !scratchSeg.MatchString(part) {
			return false
		}
	}
	return true
}
