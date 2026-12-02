package pipeline

import (
	"testing"

	"github.com/mrcyjanek/ftuna/internal/build/deps"
	"github.com/mrcyjanek/ftuna/internal/build/recipe"
)

func TestBuildWavesAarch64First(t *testing.T) {
	waves := buildWaves(recipe.AllArches, nil)
	if len(waves) != 2 || len(waves[0]) != 1 || waves[0][0] != "aarch64" {
		t.Fatalf("waves %v", waves)
	}
	if len(waves[1]) != 2 || waves[1][0] != "armv7hl" || waves[1][1] != "i486" {
		t.Fatalf("rest %v", waves[1])
	}
	only := buildWaves(recipe.AllArches, []string{"armv7hl", "i486"})
	if len(only) != 1 || only[0][0] != "armv7hl" || only[0][1] != "i486" {
		t.Fatalf("filtered %v", only)
	}
	first := buildWaves(recipe.AllArches, []string{"aarch64"})
	if len(first) != 1 || first[0][0] != "aarch64" {
		t.Fatalf("aarch64 %v", first)
	}
}

func testArchRecipe() recipe.Recipe {
	return recipe.Recipe{
		ID:     "github.com/example/app",
		Commit: "0123456789abcdef0123456789abcdef01234567",
		Arches: append([]string{}, recipe.AllArches...),
	}
}

func TestWaveTargetsSkipsFreshAarch64(t *testing.T) {
	r := testArchRecipe()
	man := publishedManifest(t, []recipe.Recipe{r})
	arm := man.Recipes[r.ID]
	ab := arm.Arches["armv7hl"]
	ab.Commit = "stale"
	arm.Arches["armv7hl"] = ab
	i486 := arm.Arches["i486"]
	i486.Commit = "stale"
	arm.Arches["i486"] = i486
	man.Recipes[r.ID] = arm
	exists := func(string) (bool, error) { return true, nil }
	waves := buildWaves(r.Arches, nil)
	got, err := waveTargets(r, waves[0], man, "5.1.0.11", exists, modeMissing, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("aarch64 should wait, got %v", got)
	}
	got, err = waveTargets(r, waves[1], man, "5.1.0.11", exists, modeMissing, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "armv7hl" || got[1] != "i486" {
		t.Fatalf("rest %v", got)
	}
}

func TestWaveTargetsRetriesFailedArchOnly(t *testing.T) {
	r := testArchRecipe()
	man := publishedManifest(t, []recipe.Recipe{r})
	exists := func(string) (bool, error) { return true, nil }
	waves := buildWaves(r.Arches, nil)
	got, err := waveTargets(r, waves[0], man, "5.1.0.11", exists, modeRetry, []string{"armv7hl", "i486"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("aarch64 retry %v", got)
	}
	got, err = waveTargets(r, waves[1], man, "5.1.0.11", exists, modeRetry, []string{"armv7hl", "i486"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "armv7hl" || got[1] != "i486" {
		t.Fatalf("failed arches %v", got)
	}
	got, err = waveTargets(r, waves[0], man, "5.1.0.11", exists, modeRetry, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "aarch64" {
		t.Fatalf("legacy retry %v", got)
	}
}

func TestSetRecipeKeepsLaterArches(t *testing.T) {
	r := testArchRecipe()
	oldCommit := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	r.Commit = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	man := publishedManifest(t, []recipe.Recipe{r})
	prev := man.Recipes[r.ID]
	prev.Commit = oldCommit
	man.Recipes[r.ID] = prev
	placed := map[string][]deps.RPM{
		"aarch64": {{File: r.ID + "/pkg.aarch64.rpm", Name: "pkg"}},
		"src":     {{File: r.ID + "/pkg.src.rpm", Name: "pkg"}},
	}
	if err := setRecipe(&man, r, placed, nil); err != nil {
		t.Fatal(err)
	}
	got := man.Recipes[r.ID]
	if got.Commit != r.Commit {
		t.Fatalf("commit %s", got.Commit)
	}
	if got.Arches["aarch64"].Commit != r.Commit || got.Arches["aarch64"].RPMs[0].File != r.ID+"/pkg.aarch64.rpm" {
		t.Fatalf("aarch64 %+v", got.Arches["aarch64"])
	}
	if got.Arches["armv7hl"].Commit != oldCommit || got.Arches["armv7hl"].RPMs[0].Name != "pkg" {
		t.Fatalf("arm was not kept: %+v", got.Arches["armv7hl"])
	}
	if got.Arches["i486"].Commit != oldCommit {
		t.Fatalf("i486 commit %s", got.Arches["i486"].Commit)
	}
	done, err := manifestComplete(r, man)
	if err != nil {
		t.Fatal(err)
	}
	if done {
		t.Fatal("arm and i486 still belong to the previous commit")
	}
}

func TestSetRecipeStampsUnbuiltArches(t *testing.T) {
	r := testArchRecipe()
	man := publishedManifest(t, []recipe.Recipe{r})
	placed := map[string][]deps.RPM{
		"aarch64": {{File: r.ID + "/pkg.aarch64.rpm", Name: "pkg"}},
		"src":     {{File: r.ID + "/pkg.src.rpm", Name: "pkg"}},
	}
	if err := setRecipe(&man, r, placed, openArches(r, placed, nil, true)); err != nil {
		t.Fatal(err)
	}
	got := man.Recipes[r.ID]
	if got.Arches["armv7hl"].Commit != staleCommit || got.Arches["i486"].Commit != staleCommit {
		t.Fatalf("later arches %+v %+v", got.Arches["armv7hl"], got.Arches["i486"])
	}
	if got.Arches["aarch64"].Commit != r.Commit || got.Arches["src"].Commit != r.Commit {
		t.Fatalf("built arches were stamped stale")
	}
	exists := func(string) (bool, error) { return true, nil }
	fresh, err := archFresh(r, got, "aarch64", "5.1.0.11", exists)
	if err != nil || !fresh {
		t.Fatalf("aarch64 fresh %v %v", fresh, err)
	}
	fresh, err = archFresh(r, got, "armv7hl", "5.1.0.11", exists)
	if err != nil || fresh {
		t.Fatalf("armv7hl should be rebuilt")
	}
}

func TestNeedsBuildStaleArch(t *testing.T) {
	r := testArchRecipe()
	man := publishedManifest(t, []recipe.Recipe{r})
	rb := man.Recipes[r.ID]
	ab := rb.Arches["i486"]
	ab.Commit = staleCommit
	rb.Arches["i486"] = ab
	man.Recipes[r.ID] = rb
	need, err := NeedsBuild(r, man, "5.1.0.11", false, func(string) (bool, error) { return true, nil })
	if err != nil {
		t.Fatal(err)
	}
	if !need {
		t.Fatal("stale i486 should rebuild")
	}
}
