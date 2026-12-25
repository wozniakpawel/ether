package pluginitems

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
)

type shelfLabelProgram struct {
	Movie, Show      []string
	MovieLevels      []string
	OwnerCollections bool
}

func shelfLabelPolicy(rank TitleRankPolicy) shelfLabelProgram {
	viewer := rank.Viewer
	if !viewer.UseOwnerTags {
		return shelfLabelProgram{}
	}
	return shelfLabelProgram{viewer.Movie.IncludeCollectionNames, viewer.Show.IncludeCollectionNames, rank.LevelTypes[core.TypeMovie], viewer.UseOwnerCollectionLabels}
}

func (p shelfLabelProgram) configured() bool {
	return len(p.Movie)+len(p.Show) != 0
}

// projection puts an item in the band of its kind (movies 4 and 5, all else 0 and
// 1), the upper one if it carries one of the labels.
func (p shelfLabelProgram) projection(d store.Dialect, key string) (string, []any) {
	if !p.configured() {
		return "0", nil
	}
	match := func(labels []string) (string, []any) {
		if len(labels) == 0 {
			return "FALSE", nil
		}
		q, args := sharefilter.OwnerTagMatchSQL([]string{key}, labels)
		if p.OwnerCollections {
			collection, bind := sharefilter.OwnerCollectionMatchSQL(d, key, labels)
			q += " OR " + collection
			args = append(args, bind...)
		}
		return q, args
	}
	movie := "FALSE"
	if len(p.MovieLevels) == 1 && p.MovieLevels[0] == "" {
		movie = "TRUE"
	} else if len(p.MovieLevels) != 0 {
		levels := make([]string, len(p.MovieLevels))
		for i, level := range p.MovieLevels {
			levels[i] = sqlString(level)
		}
		movie = "i.level IN (" + strings.Join(levels, ",") + ")"
	}
	movieMatch, movieArgs := match(p.Movie)
	showMatch, showArgs := match(p.Show)
	return "CASE WHEN " + movie + " THEN CASE WHEN " + movieMatch + " THEN 5 ELSE 4 END ELSE CASE WHEN " +
		showMatch + " THEN 1 ELSE 0 END END", append(movieArgs, showArgs...)
}

// bands are those that a viewer with these labels may see: only labelled items of a
// kind that has labels, all of one that has none.
func (p shelfLabelProgram) bands() []int {
	band := 0
	if len(p.Show) > 0 {
		band = 1
	}
	bands := []int{band}
	if p.configured() && len(p.MovieLevels) > 0 {
		band = 4
		if len(p.Movie) > 0 {
			band = 5
		}
		bands = append(bands, band)
	}
	return bands
}
