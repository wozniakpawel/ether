package main

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestLinuxUpgradeSwapShards(t *testing.T) {
	const appPackage = "./internal/app"
	lines, err := readTable(filepath.Join("..", "..", "..", tablePath))
	if err != nil {
		t.Fatal(err)
	}

	type selectors struct {
		runSuffix, skipSuffix string
		noRace                bool
	}
	for _, tc := range []struct {
		name   string
		shards map[string]selectors
	}{
		{
			name:   "TestOnlineUpgradeBySwapsMatchesOfflineUpgrade",
			shards: map[string]selectors{"app-upgrade-swaps": {}},
		},
		{
			name: "TestOnlineUpgradeFromOlderReleasesBySwapsMatchesOffline",
			// Exact version components keep all descendants together. The
			// catch-all excludes precisely those version subtrees.
			shards: map[string]selectors{
				"app-upgrade-older-swaps-v0248": {runSuffix: `/^v0\.2\.48$`},
				"app-upgrade-older-swaps-v0251": {runSuffix: `/^v0\.2\.51$`},
				"app-upgrade-older-swaps-v030":  {runSuffix: `/^v0\.3\.0$`},
				"app-upgrade-older-swaps-v035":  {runSuffix: `/^v0\.3\.5$`, noRace: true},
				"app-upgrade-older-swaps":       {skipSuffix: `/^v0\.(2\.48|2\.51|3\.0|3\.5)$`},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := "^" + tc.name + "$"
			var selected []string
			for _, l := range lines {
				if l.os != "linux" {
					continue
				}
				if want, ok := tc.shards[l.shard]; ok {
					if l.noRace != want.noRace {
						t.Errorf("%s no-race = %t, want %t", l, l.noRace, want.noRace)
					}
					wantRun := base + want.runSuffix
					wantSkip := ""
					if want.skipSuffix != "" {
						wantSkip = base + want.skipSuffix
					}
					if l.custom || !slices.Equal(l.packages, []string{appPackage}) || patternText(l.run) != wantRun || patternText(l.skip) != wantSkip {
						t.Errorf("%s must run %s with -run %q and -skip %q, got packages %v, -run %q and -skip %q", l, appPackage, wantRun, wantSkip, l.packages, patternText(l.run), patternText(l.skip))
					}
				}
				if (slices.Contains(l.packages, appPackage) || slices.Contains(l.packages, appPackage+"/...")) && (l.whole(tc.name) || l.some(tc.name)) {
					selected = append(selected, l.shard)
				}
			}
			slices.Sort(selected)
			if want := sortedKeys(tc.shards); !slices.Equal(selected, want) {
				t.Errorf("%s is selected by %v, want one row for each of %v", tc.name, selected, want)
			}
		})
	}
}

func TestLinuxUpgradeCumulativeShards(t *testing.T) {
	const (
		appPackage = "./internal/app"
		upgrade    = "app-upgrade"
		upgradeRun = `^Test(Upgrade|Online)`
	)
	lines, err := readTable(filepath.Join("..", "..", "..", tablePath))
	if err != nil {
		t.Fatal(err)
	}
	moved := map[string]string{
		"TestOnlineUpgradeMatchesOfflineUpgrade":                    "app-upgrade-parity",
		"TestUpgradeBeta7SeedBatchMatchesSingleRowInserts":          "app-upgrade-seed-batch",
		"TestUpgradeFromOlderReleasesStoppedAnywhereMatchesOffline": "app-upgrade-stopped",
	}
	// Retain the exclusions for tests that already had dedicated runners.
	wantSkip := []string{
		"^TestUpgradeWorkBeforeListeningIsConstant$",
		"^TestOnlineUpgradeFromOlderReleasesMatchesOffline$",
		"^TestOnlineBackfillChunksAreBounded$",
		"^TestOnlineUpgradeBySwapsMatchesOfflineUpgrade$",
		"^TestOnlineUpgradeFromOlderReleasesBySwapsMatchesOffline$",
		"^TestUpgradeFromReleaseWorkBeforeListeningIsConstant$",
	}
	for name := range moved {
		wantSkip = append(wantSkip, "^"+name+"$")
	}
	slices.Sort(wantSkip)

	var upgradeRows int
	selected := map[string][]string{}
	for _, l := range lines {
		if l.os != "linux" {
			continue
		}
		if l.shard == upgrade {
			upgradeRows++
			gotSkip := strings.Split(patternText(l.skip), "|")
			slices.Sort(gotSkip)
			if l.custom || !slices.Equal(l.packages, []string{appPackage}) || patternText(l.run) != upgradeRun || !slices.Equal(gotSkip, wantSkip) {
				t.Errorf("%s must run %s with -run %q and exclude only %v", l, appPackage, upgradeRun, wantSkip)
			}
		}
		for name, shard := range moved {
			if l.shard == shard && (l.custom || !slices.Equal(l.packages, []string{appPackage}) || patternText(l.run) != "^"+name+"$" || l.skip.set()) {
				t.Errorf("%s must select exactly %s and all its subtests in %s", l, name, appPackage)
			}
			if (slices.Contains(l.packages, appPackage) || slices.Contains(l.packages, appPackage+"/...")) && (l.whole(name) || l.some(name)) {
				selected[name] = append(selected[name], l.shard)
			}
		}
	}
	if upgradeRows != 1 {
		t.Errorf("%s must have one Linux row, found %d", upgrade, upgradeRows)
	}
	for name, shard := range moved {
		if !slices.Equal(selected[name], []string{shard}) {
			t.Errorf("%s must run exactly once in %s, found %v", name, shard, selected[name])
		}
	}
}

func TestLinuxSourceOfferRepairShard(t *testing.T) {
	const appPackage = "./internal/app"
	const testName = "TestSourceOfferMigrationFailureRepair"
	const shard = "app-source-offer-repair"
	lines, err := readTable(filepath.Join("..", "..", "..", tablePath))
	if err != nil {
		t.Fatal(err)
	}
	var selected []string
	for _, l := range lines {
		if l.os != "linux" || !(slices.Contains(l.packages, appPackage) || slices.Contains(l.packages, appPackage+"/...")) {
			continue
		}
		if l.whole(testName) || l.some(testName) {
			selected = append(selected, l.shard)
			if l.noRace || l.custom || l.some(testName) || l.partial(testName) {
				t.Errorf("%s must run the whole repair test with -race", l)
			}
		}
	}
	if !slices.Equal(selected, []string{shard}) {
		t.Errorf("%s is selected by %v, want [%s]", testName, selected, shard)
	}
}

func TestLinuxUpgradePreListenShard(t *testing.T) {
	const (
		appPackage      = "./internal/app"
		upgrade         = "app-upgrade"
		preListen       = "app-upgrade-pre-listen"
		preListenV040   = "app-upgrade-pre-listen-v040"
		releaseTest     = "TestUpgradeFromReleaseWorkBeforeListeningIsConstant"
		releaseSelector = "^" + releaseTest + "$"
		v040Selector    = releaseSelector + `/^v0\.4\.0$`
		constantTest    = "TestUpgradeWorkBeforeListeningIsConstant"
	)
	lines, err := readTable(filepath.Join("..", "..", "..", tablePath))
	if err != nil {
		t.Fatal(err)
	}

	var exclusions int
	selected := map[string][]string{}
	for _, l := range lines {
		if l.os != "linux" {
			continue
		}
		switch l.shard {
		case upgrade:
			for _, selector := range strings.Split(patternText(l.skip), "|") {
				if selector == releaseSelector {
					exclusions++
				}
			}
		case preListen:
			if l.custom || !slices.Equal(l.packages, []string{appPackage}) || patternText(l.run) != releaseSelector || patternText(l.skip) != v040Selector {
				t.Errorf("%s must select %s with only v0.4.0 excluded in %s", l, releaseTest, appPackage)
			}
		case preListenV040:
			if l.custom || !slices.Equal(l.packages, []string{appPackage}) || patternText(l.run) != v040Selector || l.skip.set() {
				t.Errorf("%s must select exactly %s/v0.4.0 and all its subtests in %s", l, releaseTest, appPackage)
			}
		}
		if !slices.Contains(l.packages, appPackage) && !slices.Contains(l.packages, appPackage+"/...") {
			continue
		}
		for _, name := range []string{releaseTest, constantTest} {
			if name == constantTest && (l.some(name) || l.partial(name)) {
				t.Errorf("%s partially selects %s", l, name)
			}
			if l.whole(name) || l.some(name) {
				selected[name] = append(selected[name], l.shard)
			}
		}
	}
	if exclusions != 1 {
		t.Errorf("%s must exclude %s exactly once, found %d exclusions", upgrade, releaseTest, exclusions)
	}
	slices.Sort(selected[releaseTest])
	if !slices.Equal(selected[releaseTest], []string{preListen, preListenV040}) {
		t.Errorf("%s must be partitioned between %s and %s, found %v", releaseTest, preListen, preListenV040, selected[releaseTest])
	}
	if !slices.Equal(selected[constantTest], []string{"app-upgrade-constant"}) {
		t.Errorf("%s must run exactly once in app-upgrade-constant, found %v", constantTest, selected[constantTest])
	}
}

func TestWindowsUpgradeSwapShards(t *testing.T) {
	const (
		preListen      = "app-upgrade-pre-listen"
		releaseTest    = "TestUpgradeFromReleaseWorkBeforeListeningIsConstant"
		releasePattern = "^" + releaseTest + "$"
		appPackage     = "./internal/app"
		upgrade        = "app-upgrade"
		olderSwaps     = "app-upgrade-older-swaps"
		swapTest       = "TestOnlineUpgradeFromOlderReleasesBySwapsMatchesOffline"
		swapPattern    = "^" + swapTest + "$"
		upgradeRun     = `^Test(Upgrade|Online)`
	)
	lines, err := readTable(filepath.Join("..", "..", "..", tablePath))
	if err != nil {
		t.Fatal(err)
	}
	var appLines []*line
	for _, l := range lines {
		if l.os != "windows" {
			continue
		}
		switch l.shard {
		case upgrade:
			if l.custom || !slices.Equal(l.packages, []string{appPackage}) || patternText(l.run) != upgradeRun || patternText(l.skip) != swapPattern+"|"+releasePattern {
				t.Errorf("%s must exclude only %s and %s from the original upgrade selector", l, swapTest, releaseTest)
			}
		case preListen:
			if l.custom || !slices.Equal(l.packages, []string{appPackage}) || patternText(l.run) != releasePattern || l.skip.set() {
				t.Errorf("%s must select exactly %s and all its subtests in %s", l, releaseTest, appPackage)
			}
		case olderSwaps:
			if l.custom || !slices.Equal(l.packages, []string{appPackage}) || patternText(l.run) != swapPattern || l.skip.set() {
				t.Errorf("%s must select exactly %s and all its subtests in %s", l, swapTest, appPackage)
			}
		}
		if slices.Contains(l.packages, appPackage) || slices.Contains(l.packages, appPackage+"/...") {
			appLines = append(appLines, l)
		}
	}
	names, err := listTests("windows", "github.com/braedonsaunders/ether/internal/app")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{swapTest, releaseTest} {
		if !slices.Contains(names, name) {
			t.Fatalf("%s is missing from the Windows app tests", name)
		}
	}
	wasUpgrade := regexp.MustCompile(upgradeRun)
	for _, name := range names {
		if !wasUpgrade.MatchString(name) {
			continue
		}
		wantShard := upgrade
		if name == swapTest {
			wantShard = olderSwaps
		} else if name == releaseTest {
			wantShard = preListen
		}
		var selected []string
		for _, l := range appLines {
			if l.some(name) || l.partial(name) {
				t.Errorf("%s must run with all its subtests, found a partial selection in %s", name, l)
			}
			if l.whole(name) || l.some(name) {
				selected = append(selected, l.shard)
			}
		}
		if !slices.Equal(selected, []string{wantShard}) {
			t.Errorf("%s must run exactly once in %s, found %v", name, wantShard, selected)
		}
	}
}

func TestLinuxAppGIShards(t *testing.T) {
	const (
		appPackage   = "./internal/app"
		giShard      = "app-2-gi"
		homeShard    = "app-2-gi-home-upgrade"
		homeTestName = "TestHomeDuringUpgradeIsConstantAndCached"
	)
	lines, err := readTable(filepath.Join("..", "..", "..", tablePath))
	if err != nil {
		t.Fatal(err)
	}
	names, err := listTests("linux", "github.com/braedonsaunders/ether/internal/app")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(names, homeTestName) {
		t.Fatalf("%s is missing from the Linux app tests", homeTestName)
	}
	var appLines []*line
	for _, l := range lines {
		if l.os == "linux" && (slices.Contains(l.packages, appPackage) || slices.Contains(l.packages, appPackage+"/...")) {
			appLines = append(appLines, l)
		}
	}
	gi := regexp.MustCompile(`^Test[G-I]`)
	for _, name := range names {
		inGI := gi.MatchString(name)
		wantShard := giShard
		if name == homeTestName {
			wantShard = homeShard
		}
		var selected []string
		for _, l := range appLines {
			if !l.whole(name) && !l.some(name) {
				continue
			}
			if inGI {
				selected = append(selected, l.shard)
				if l.some(name) || l.partial(name) {
					t.Errorf("%s must run with all its subtests, found a partial selection in %s", name, l)
				}
			} else if l.shard == giShard || l.shard == homeShard {
				t.Errorf("%s selects %s outside G-I", l, name)
			}
		}
		if inGI && !slices.Equal(selected, []string{wantShard}) {
			t.Errorf("%s must run exactly once in %s, found %v", name, wantShard, selected)
		}
	}
}

func TestLinuxAppABAndJLShards(t *testing.T) {
	const appPackage = "./internal/app"
	lines, err := readTable(filepath.Join("..", "..", "..", tablePath))
	if err != nil {
		t.Fatal(err)
	}
	names, err := listTests("linux", "github.com/braedonsaunders/ether/internal/app")
	if err != nil {
		t.Fatal(err)
	}
	var appLines []*line
	for _, l := range lines {
		if l.os == "linux" && (slices.Contains(l.packages, appPackage) || slices.Contains(l.packages, appPackage+"/...")) {
			appLines = append(appLines, l)
		}
	}
	for _, name := range []string{
		"TestAdapterKindVisibleAndBrowseRules",
		"TestLogicalRestoreCollectionReleasesWithPendingWork",
	} {
		if !slices.Contains(names, name) {
			t.Errorf("%s is missing from the Linux app tests", name)
		}
	}

	// The first matching rule gives the intended owner. The catch-all
	// rules preserve the original A-B and J-L inventories.
	assignments := []struct {
		shard string
		match *regexp.Regexp
	}{
		{"app-1-ab-adapter-arr", regexp.MustCompile(`^Test(Adapter|Arr)`)},
		{"app-1-ab-admin-app", regexp.MustCompile(`^Test(Admin|App)`)},
		{"app-1-ab", regexp.MustCompile(`^Test[AB]`)},
		{"app-2-jl-keep-library", regexp.MustCompile(`^Test(K|LAN|Lab|Lib)`)},
		{"app-2-jl-local-restore", regexp.MustCompile(`^Test(Local[A-Z]|LogicalRestore)`)},
		{"app-2-jl", regexp.MustCompile(`^Test[J-L]`)},
	}
	partitionShards := map[string]bool{}
	for _, assignment := range assignments {
		partitionShards[assignment.shard] = true
	}
	for _, name := range names {
		var wantShard string
		for _, assignment := range assignments {
			if assignment.match.MatchString(name) {
				wantShard = assignment.shard
				break
			}
		}
		var selected []string
		for _, l := range appLines {
			if !l.whole(name) && !l.some(name) {
				continue
			}
			if wantShard != "" {
				selected = append(selected, l.shard)
				if l.some(name) || l.partial(name) {
					t.Errorf("%s must run with all its subtests, found a partial selection in %s", name, l)
				}
			} else if partitionShards[l.shard] {
				t.Errorf("%s selects %s outside A-B and J-L", l, name)
			}
		}
		if wantShard != "" && !slices.Equal(selected, []string{wantShard}) {
			t.Errorf("%s must run exactly once in %s, found %v", name, wantShard, selected)
		}
	}
}

func TestLinuxAppTZShards(t *testing.T) {
	const (
		appPackage = "./internal/app"
		catchAll   = "app-3-tz"
		vShard     = "app-3-tz-v"
	)
	lines, err := readTable(filepath.Join("..", "..", "..", tablePath))
	if err != nil {
		t.Fatal(err)
	}
	var appLines []*line
	partitionRows := map[string]int{}
	for _, l := range lines {
		if l.os != "linux" {
			continue
		}
		if l.shard == catchAll || l.shard == vShard {
			partitionRows[l.shard]++
			if l.custom || !slices.Equal(l.packages, []string{appPackage}) {
				t.Errorf("%s must run %s from the shard table", l, appPackage)
			}
		}
		if slices.Contains(l.packages, appPackage) || slices.Contains(l.packages, appPackage+"/...") {
			appLines = append(appLines, l)
		}
	}
	for _, shard := range []string{catchAll, vShard} {
		if partitionRows[shard] != 1 {
			t.Errorf("%s must have one Linux row, found %d", shard, partitionRows[shard])
		}
	}

	names, err := listTests("linux", "github.com/braedonsaunders/ether/internal/app")
	if err != nil {
		t.Fatal(err)
	}
	// Include future names outside the ASCII letter ranges of the other shards.
	names = append(names, "Test_Example", "Test1", "TestÉclair", "Test", "FuzzExample", "Example")
	original := regexp.MustCompile(`^Test[^A-SU]`)
	for _, name := range names {
		inOriginal := original.MatchString(name)
		var selected []string
		for _, l := range appLines {
			if !l.whole(name) && !l.some(name) {
				continue
			}
			if inOriginal {
				selected = append(selected, l.shard)
				if l.some(name) || l.partial(name) {
					t.Errorf("%s must run with all its subtests, found a partial selection in %s", name, l)
				}
			} else if l.shard == catchAll || l.shard == vShard {
				t.Errorf("%s selects %s outside the original T-Z inventory", l, name)
			}
		}
		if inOriginal {
			wantShard := catchAll
			if strings.HasPrefix(name, "TestV") {
				wantShard = vShard
			}
			if !slices.Equal(selected, []string{wantShard}) {
				t.Errorf("%s must run exactly once in %s, found %v", name, wantShard, selected)
			}
		}
	}
}

func TestLinuxPlexQZShards(t *testing.T) {
	const (
		plexTree  = "./internal/frontends/plex/..."
		catchAll  = "plex-q-z"
		playlists = "plex-q-z-smart-playlists"
	)
	lines, err := readTable(filepath.Join("..", "..", "..", tablePath))
	if err != nil {
		t.Fatal(err)
	}
	plexLines := map[string]*line{}
	for _, l := range lines {
		if l.os != "linux" || (l.shard != catchAll && l.shard != playlists) {
			continue
		}
		if l.custom || !slices.Equal(l.packages, []string{plexTree}) || plexLines[l.shard] != nil {
			t.Fatalf("%s must be the only row for its shard and run the whole Plex package tree", l)
		}
		plexLines[l.shard] = l
	}
	if plexLines[catchAll] == nil || plexLines[playlists] == nil {
		t.Fatalf("expected both %s and %s in the Linux table", catchAll, playlists)
	}

	oldSkip := regexp.MustCompile(`^Test[A-P]`)
	check := func(pkg, name string) {
		t.Helper()
		var selected []string
		for _, l := range plexLines {
			if l.some(name) || l.partial(name) {
				t.Errorf("%s: %s must run with all its subtests in %s", pkg, name, l)
			}
			if l.whole(name) {
				selected = append(selected, l.shard)
			}
		}
		if oldSkip.MatchString(name) {
			if len(selected) != 0 {
				t.Errorf("%s: %s was excluded by the old shard, now selected by %v", pkg, name, selected)
			}
			return
		}
		if len(selected) != 1 {
			t.Errorf("%s: %s must run in exactly one of the split shards, found %v", pkg, name, selected)
		}
		if strings.HasPrefix(name, "Test") && strings.Contains(name, "SmartPlaylist") && !slices.Equal(selected, []string{playlists}) {
			t.Errorf("%s: %s must run in %s, found %v", pkg, name, playlists, selected)
		}
	}
	for _, name := range []string{"Test", "Test_Example", "Test1", "TestÉclair", "FuzzExample", "Example", "TestNewSmartPlaylist"} {
		check("sample names", name)
	}
	packages, err := importPaths("linux", []string{"github.com/braedonsaunders/ether/internal/frontends/plex/..."})
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range packages {
		names, err := listTests("linux", pkg)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			check(pkg, name)
		}
	}
}

func TestEveryGoTestHasTheOneLimit(t *testing.T) {
	for workflow, ok := range map[string]bool{
		"        run: go test -timeout \"$GO_TEST_LIMIT\" ./...\n":             true,
		"        # the go test commands are elsewhere\n":                       true,
		"        run: go test -timeout 35m ./internal/livetv/...\n":            false,
		"          run_ci_check env A=b go test ./internal/livetv/... # ten\n": false,
	} {
		if err := checkLimits(workflow); (err == nil) != ok {
			t.Errorf("%q: %v", workflow, err)
		}
	}
}
