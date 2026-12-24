package core

// Rating sorts order catalogue movies and shows by a vote-weighted rating,
// so a title rated by a few hundred people does not outrank one rated as
// highly by tens of thousands. It is the Bayesian average
//
//	(v*R + m*C) / (v + m)
//
// of the title's average R over v votes, pulled toward the prior mean C with
// the weight of m votes: the prior personalize's quality guards use (C = 6.4,
// TMDB's average; m = 1,000 votes for a movie and 300 for a show). C is fixed
// rather than recomputed from each catalogue, so a title's value changes only
// when its own rating or votes do. The displayed rating stays the average.
const (
	RatingPriorMean       = 6.4
	RatingPriorVotesMovie = 1000
	RatingPriorVotesShow  = 300
)

// WeightedRating is the value a rating sort orders a title of typ by. An
// unrated title (rating 0) keeps 0. A title without a vote count (such as a
// plugin item) and seasons, episodes and other types keep their plain
// rating. The catalogue computes the same value in SQL with the same
// floating-point operations.
func WeightedRating(typ MediaType, rating float64, votes int) float64 {
	switch {
	case rating <= 0:
		return 0
	case votes <= 0:
		return rating
	case typ == TypeMovie:
		return (rating*float64(votes) + RatingPriorVotesMovie*RatingPriorMean) / float64(votes+RatingPriorVotesMovie)
	case typ == TypeShow:
		return (rating*float64(votes) + RatingPriorVotesShow*RatingPriorMean) / float64(votes+RatingPriorVotesShow)
	}
	return rating
}
