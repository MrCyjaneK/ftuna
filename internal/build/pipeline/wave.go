package pipeline

import (
	"fmt"
	"sort"

	"github.com/mrcyjanek/ftuna/internal/build/deps"
	"github.com/mrcyjanek/ftuna/internal/build/recipe"
)

const staleCommit = "stale"

type buildMode int

const (
	modeMissing buildMode = iota
	modeForce
	modeRetry
)

// buildWaves splits a run so aarch64 is built and published before the
// other architectures. only limits the run; an empty list uses every
// architecture in used.
func buildWaves(used, only []string) [][]string {
	allow := map[string]bool{}
	if len(only) == 0 {
		for _, arch := range used {
			allow[arch] = true
		}
	} else {
		for _, arch := range only {
			allow[arch] = true
		}
	}
	var first, rest []string
	for _, arch := range recipe.AllArches {
		if !allow[arch] {
			continue
		}
		if arch == "aarch64" {
			first = append(first, arch)
			continue
		}
		rest = append(rest, arch)
	}
	var waves [][]string
	if len(first) > 0 {
		waves = append(waves, first)
	}
	if len(rest) > 0 {
		waves = append(waves, rest)
	}
	return waves
}

func knownArchList(arches []string) error {
	seen := map[string]bool{}
	for _, arch := range arches {
		ok := false
		for _, known := range recipe.AllArches {
			if arch == known {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("unknown arch %q", arch)
		}
		if seen[arch] {
			return fmt.Errorf("duplicate arch %s", arch)
		}
		seen[arch] = true
	}
	return nil
}

// waveTargets is the architectures of this recipe to build in wave.
// A forced recipe builds every architecture in the wave. A retry of an
// older failure does too. A retry that recorded failed architectures
// builds those and any architecture that is not published yet.
// refreshSrc rebuilds one architecture when the source RPM is missing
// and the binaries are already published.
func waveTargets(r recipe.Recipe, wave []string, man Manifest, version string, exists func(string) (bool, error), mode buildMode, failed []string, refreshSrc bool) ([]string, error) {
	inWave := archesIn(r.Arches, wave)
	if mode == modeForce || (mode == modeRetry && len(failed) == 0) {
		return inWave, nil
	}
	rb := man.Recipes[r.ID]
	var stale []string
	for _, arch := range inWave {
		fresh, err := archFresh(r, rb, arch, version, exists)
		if err != nil {
			return nil, err
		}
		if !fresh {
			stale = append(stale, arch)
		}
	}
	if mode == modeRetry {
		stale = mergeArchList(stale, archesIn(failed, wave))
	}
	if len(stale) == 0 && refreshSrc && len(inWave) > 0 {
		fresh, err := archFresh(r, rb, "src", version, exists)
		if err != nil {
			return nil, err
		}
		if !fresh {
			return inWave[:1], nil
		}
	}
	return stale, nil
}

func leadWave(waves [][]string, arches []string) []string {
	for _, wave := range waves {
		if len(archesIn(arches, wave)) > 0 {
			return wave
		}
	}
	return nil
}

func archesIn(have, want []string) []string {
	ok := map[string]bool{}
	for _, arch := range want {
		ok[arch] = true
	}
	var out []string
	for _, arch := range have {
		if ok[arch] {
			out = append(out, arch)
		}
	}
	return out
}

func mergeArchList(lists ...[]string) []string {
	seen := map[string]bool{}
	for _, list := range lists {
		for _, arch := range list {
			if arch != "" {
				seen[arch] = true
			}
		}
	}
	var out []string
	for _, arch := range recipe.AllArches {
		if seen[arch] {
			out = append(out, arch)
			delete(seen, arch)
		}
	}
	var extra []string
	for arch := range seen {
		extra = append(extra, arch)
	}
	sort.Strings(extra)
	return append(out, extra...)
}

func dropArchList(have, drop []string) []string {
	gone := map[string]bool{}
	for _, arch := range drop {
		gone[arch] = true
	}
	var out []string
	for _, arch := range have {
		if !gone[arch] {
			out = append(out, arch)
		}
	}
	return out
}

// manifestComplete reports whether every architecture and the source RPM
// were recorded for this commit and the current patches and overlay checksum.
// It does not ask S3, because the upload follows the manifest update.
func manifestComplete(r recipe.Recipe, man Manifest) (bool, error) {
	sum, err := InputSum(r)
	if err != nil {
		return false, err
	}
	rb, ok := man.Recipes[r.ID]
	if !ok || rb.Commit != r.Commit || rb.Inputs != sum || !sameStrings(rb.Repos, r.Repos) {
		return false, nil
	}
	for _, arch := range append(append([]string{}, r.Arches...), "src") {
		ab, ok := rb.Arches[arch]
		if !ok || len(ab.RPMs) == 0 {
			return false, nil
		}
		// An empty commit is a manifest from before per-arch builds.
		if ab.Commit != "" && ab.Commit != r.Commit {
			return false, nil
		}
	}
	return true, nil
}

// openArches are published architectures this forced build has not replaced
// yet. Stamping them stale makes a later run build them instead of keeping
// RPMs from before the inputs changed.
func openArches(r recipe.Recipe, byArch map[string][]deps.RPM, done map[string]bool, stamp bool) []string {
	if !stamp {
		return nil
	}
	var out []string
	for _, arch := range append(append([]string{}, r.Arches...), "src") {
		if done[arch] {
			continue
		}
		if _, ok := byArch[arch]; ok {
			continue
		}
		out = append(out, arch)
	}
	return out
}
