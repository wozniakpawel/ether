package catalog

import (
	"context"
	"slices"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRelevanceWordsSplitsElisionsOnly(t *testing.T) {
	for name, want := range map[string][]string{
		"Anatomie d'une chute":             {"anatomie", "d", "une", "chute"},
		"Le Cronache di Narnia: L'armadio": {"le", "cronache", "di", "narnia", "l", "armadio"},
		"Qu'il était bon":                  {"qu", "il", "etait", "bon"},
		"Jodorowsky's Dune":                {"jodorowskys", "dune"},
		"It's a Wonderful Life":            {"its", "a", "wonderful", "life"},
		"Spider-Man: No Way Home":          {"spiderman", "no", "way", "home"},
		"Alien³":                           {"alien"},
		"Léon":                             {"leon"},
		"Rock 'n' Roll High School":        {"rock", "n", "roll", "high", "school"},
		"Shoot 'Em Up":                     {"shoot", "em", "up"},
		"Chroniques sexuelles d'une famille d'aujourd'hui": {"chroniques", "sexuelles", "d", "une", "famille", "d", "aujourdhui"},
	} {
		if got := relevanceWords(name); !slices.Equal(got, want) {
			t.Errorf("relevanceWords(%q) = %q, want %q", name, got, want)
		}
	}
}

// The queries the owner checked in Infuse on 20 Dec 2026, against the part
// of the live catalogue they reach (viewerSearchFixture). Infuse sorts what
// it gets by name, so the set is what the viewer sees. Every fixture title
// is in the window, as if the candidate search had found all of them: the
// cut alone decides what stays.
func TestViewerSearchAnswersWithTitlesNamed(t *testing.T) {
	c, err := New(store.OpenTest(t), nil, config.Catalog{MinPopularity: 5, MinVotes: 100}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		// exactly, when set, is the whole set.
		exactly []string
		has     []string
		hasNot  []string
	}{
		{query: "dune", exactly: []string{"Dune 2021", "Dune 1984", "Dune: Part Two 2024", "Dune: Part Three 2026", "Jodorowsky's Dune 2013",
			"Frank Herbert's Dune 2000", "Frank Herbert's Children of Dune 2003", "Dune: Prophecy 2024", "Dune Buggy 2004"}},
		{query: "Dune", exactly: []string{"Dune 2021", "Dune 1984", "Dune: Part Two 2024", "Dune: Part Three 2026", "Jodorowsky's Dune 2013",
			"Frank Herbert's Dune 2000", "Frank Herbert's Children of Dune 2003", "Dune: Prophecy 2024", "Dune Buggy 2004"}},
		{query: "matrix", exactly: []string{"The Matrix 1999", "The Matrix Reloaded 2003", "The Matrix Revolutions 2003", "The Matrix Resurrections 2021", "The Matrix Revisited 2001"}},
		// Episodes named with the word stay (clients list them apart);
		// those only a person in their credits reached do not.
		{query: "troy", exactly: []string{"Troy 2004", "Lemon of Troy 1995"}},
		{query: "alien", has: []string{"Alien 1979", "Aliens 1986", "Alien³ 1992", "Alien Resurrection 1997", "Alien: Covenant 2017", "Alien: Romulus 2024", "AVP: Alien vs. Predator 2004"},
			hasNot: []string{"Predator 1987", "The Deadly Spawn 1983", "Alienoid 2022", "Aliens in the Attic 2009"}},
		{query: "godfather", has: []string{"The Godfather 1972", "The Godfather Part II 1974", "The Godfather Part III 1990"}, hasNot: []string{"Tokyo Godfathers 2003", "3 Godfathers 1948"}},
		{query: "heat", has: []string{"Heat 1995", "The Heat 2013", "Red Heat 1988", "Body Heat 1981"},
			hasNot: []string{"Heathers 1989", "Heatwave 2022", "Iron Man 3 2013", "Inferno 1999", "Heather Graham 1999", "Heath Ledger 2001"}},
		{query: "up", has: []string{"Up 2009", "Up in the Air 2009", "Up in Smoke 1978"},
			hasNot: []string{"Finding Nemo 2003", "The Pursuit of Happyness 2006", "Meet the Fockers 2004", "The Last Kingdom 2015", "Upgrade 2018", "Upside Down 2012", "Hope 2026"}},
		{query: "her", has: []string{"Her 2013"},
			hasNot: []string{"Drive 2011", "Everything Everywhere All at Once 2022", "Hereditary 2018", "Hercules 1997", "Band of Brothers 2001", "Sister Death 2023", "Everything's Gonna Be Great 1998"}},
		{query: "it", has: []string{"IT 2017", "IT Chapter Two 2019", "It Follows 2015", "The IT Crowd 2006"},
			hasNot: []string{"Gone Girl 2014", "Finding Nemo 2003", "I, Tonya 2017", "Thir13en Ghosts 2001", "Miracle on 34th Street 1947", "The Italian Job 2003"}},
		{query: "seven", has: []string{"Seven Samurai 1954", "Seven Pounds 2008", "Se7en 1995"}, hasNot: []string{"The Seventh Seal 1957", "Seventh Son 2014"}},
		{query: "rocky", has: []string{"Rocky 1976", "Rocky II 1979", "Rocky Balboa 2006", "The Rocky Horror Picture Show 1975"}, hasNot: []string{"A Knight's Tale 2001", "American Experience 1988"}},
		{query: "the thing", has: []string{"The Thing 1982", "The Thing 2011", "The Thing from Another World 1951"},
			hasNot: []string{"Things Heard & Seen 2021", "Stranger Things 2016", "Poor Things 2023", "Things to Come 1936"}},
		{query: "star wars", has: []string{"Star Wars 1977", "The Empire Strikes Back 1980", "Return of the Jedi 1983", "Rogue One: A Star Wars Story 2016", "The Mandalorian 2019", "Andor 2022"}},
		{query: "lord of the rings", exactly: []string{"The Lord of the Rings 1978", "The Lord of the Rings: The Fellowship of the Ring 2001", "The Lord of the Rings: The Return of the King 2003",
			"The Lord of the Rings: The Two Towers 2002", "The Lord of the Rings: The Rings of Power 2022", "The Lord of the Rings: The War of the Rohirrim 2024"}},
		{query: "harry potter", has: []string{"Harry Potter and the Philosopher's Stone 2001", "Harry Potter and the Deathly Hallows: Part 2 2011"}},
		{query: "blade runner", exactly: []string{"Blade Runner 1982", "Blade Runner 2049 2017", "Blade Runner 2099 2026", "Blade Runner: Black Out 2022 2017"}},
		{query: "interstellar", exactly: []string{"Interstellar 2014", "Interstellar: Nolan's Odyssey 2014"}},
		{query: "1917", exactly: []string{"1917 2019"}},
		{query: "se7en", exactly: []string{"Se7en 1995"}},
		{query: "amelie", exactly: []string{"Amélie 2001", "Little Amélie or the Character of Rain 2025"}},
		{query: "léon", has: []string{"Léon: The Professional 1994"},
			hasNot: []string{"The Chronicles of Narnia: The Lion, the Witch and the Wardrobe 2005", "Terrifier 2 2022", "Losin' It 1983", "Lion's Heart 2013", "Porto Leone: Στη γειτονιά με τα κόκκινα φανάρια 2025"}},
		{query: "spirited away", exactly: []string{"Spirited Away 2001"}},
		{query: "parasite", exactly: []string{"Parasite 2019"}},
		{query: "joker", has: []string{"Joker 2019", "Joker: Folie à Deux 2024"}, hasNot: []string{"Impractical Jokers: The Movie 2020", "Joker's House 2019"}},
		// An episode's show is one of its names.
		{query: "breaking bad", exactly: []string{"Ozymandias 2013"}},
		{query: "monster garage", exactly: []string{"Dune Buggy 2004"}},
		// An episode named as typed answers when no film or show does.
		{query: "ozymandias", exactly: []string{"Ozymandias 2013"}},
		// A query no name answers keeps everything: it is a person's name,
		// and the credits (or a spelling correction) are the answer.
		{query: "troy miller", has: []string{"Tom's Divorce 2009", "Go Big or Go Home 2011", "Dune 2021"}},
	} {
		var got []string
		for _, item := range c.keepViewerSearch(context.Background(), tc.query, viewerSearchFixture()) {
			got = append(got, item.Title+" "+strconv.Itoa(item.Year))
		}
		if tc.exactly != nil {
			want := slices.Clone(tc.exactly)
			slices.Sort(want)
			sorted := slices.Clone(got)
			slices.Sort(sorted)
			if !slices.Equal(sorted, want) {
				t.Errorf("%q = %q, want %q", tc.query, got, tc.exactly)
			}
		}
		for _, want := range tc.has {
			if !slices.Contains(got, want) {
				t.Errorf("%q = %q, missing %q", tc.query, got, want)
			}
		}
		for _, unwanted := range tc.hasNot {
			if slices.Contains(got, unwanted) {
				t.Errorf("%q = %q, holds %q", tc.query, got, unwanted)
			}
		}
	}
}

// The kept titles are ordered by tier, stably: the exact title first, then
// the titles beginning with the words, then those holding them, each in
// the relevance order it had.
func TestViewerSearchOrdersByTier(t *testing.T) {
	c, err := New(store.OpenTest(t), nil, config.Catalog{MinPopularity: 5, MinVotes: 100}, nil)
	if err != nil {
		t.Fatal(err)
	}
	items := []core.Title{
		{Key: core.MovieKey(191720), Type: core.TypeMovie, Title: "Jodorowsky's Dune", VoteCount: 800},
		{Key: core.MovieKey(693134), Type: core.TypeMovie, Title: "Dune: Part Two", VoteCount: 9354},
		{Key: core.MovieKey(438631), Type: core.TypeMovie, Title: "Dune", VoteCount: 16358},
		{Key: core.MovieKey(915935), Type: core.TypeMovie, Title: "Anatomy of a Fall", OriginalTitle: "Anatomie d'une chute", VoteCount: 3664},
		{Key: core.MovieKey(841), Type: core.TypeMovie, Title: "Dune", VoteCount: 3679},
	}
	var got []string
	for _, item := range c.keepViewerSearch(context.Background(), "dune", items) {
		got = append(got, item.Title)
	}
	if want := []string{"Dune", "Dune", "Dune: Part Two", "Jodorowsky's Dune"}; !slices.Equal(got, want) {
		t.Fatalf("order = %q, want %q", got, want)
	}
}
