package personalize

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// These projections define the Home publication format independently of
// protocol JSON and catalogue structs. Map fields explicitly when their
// runtime representations contain other structs.
func mapOutputPointer[A, B any](in *A, convert func(A) B) *B {
	if in == nil {
		return nil
	}
	out := convert(*in)
	return &out
}

type outputIDs struct {
	TMDB int64  `json:"tmdb,omitzero"`
	IMDB string `json:"imdb,omitzero"`
	TVDB int64  `json:"tvdb,omitzero"`
}

func encodeOutputIDs(v core.IDs) outputIDs { return outputIDs(v) }
func decodeOutputIDs(v outputIDs) core.IDs { return core.IDs(v) }

type outputKindDetailFact struct {
	Field string `json:"field,omitzero"`
	Label string `json:"label,omitzero"`
	Value string `json:"value,omitzero"`
}

func encodeOutputKindDetailFact(v core.KindDetailFact) outputKindDetailFact {
	return outputKindDetailFact(v)
}
func decodeOutputKindDetailFact(v outputKindDetailFact) core.KindDetailFact {
	return core.KindDetailFact(v)
}

type outputKindTitlePresentation struct {
	CardShape     string                  `json:"cardShape,omitzero"`
	ViewerActions *[]string               `json:"viewerActions,omitzero"`
	DetailFacts   *[]outputKindDetailFact `json:"detailFacts,omitzero"`
}

func encodeOutputKindTitlePresentation(v core.KindTitlePresentation) outputKindTitlePresentation {
	return outputKindTitlePresentation{
		CardShape:     v.CardShape,
		ViewerActions: v.ViewerActions,
		DetailFacts: mapOutputPointer(v.DetailFacts, func(facts []core.KindDetailFact) []outputKindDetailFact {
			return mapOutput(facts, encodeOutputKindDetailFact)
		}),
	}
}

func decodeOutputKindTitlePresentation(v outputKindTitlePresentation) core.KindTitlePresentation {
	return core.KindTitlePresentation{
		CardShape:     v.CardShape,
		ViewerActions: v.ViewerActions,
		DetailFacts: mapOutputPointer(v.DetailFacts, func(facts []outputKindDetailFact) []core.KindDetailFact {
			return mapOutput(facts, decodeOutputKindDetailFact)
		}),
	}
}

type outputChapter struct {
	ID    int64         `json:"id,omitzero"`
	Title string        `json:"title,omitzero"`
	Start time.Duration `json:"start,omitzero"`
	End   time.Duration `json:"end,omitzero"`
}

func encodeOutputChapter(v core.Chapter) outputChapter { return outputChapter(v) }
func decodeOutputChapter(v outputChapter) core.Chapter { return core.Chapter(v) }

type outputTitleAudio struct {
	Chapter  *outputChapter  `json:"chapter,omitzero"`
	Chapters []outputChapter `json:"chapters,omitzero"`
}

func encodeOutputTitleAudio(v core.TitleAudio) outputTitleAudio {
	return outputTitleAudio{
		Chapter:  mapOutputPointer(v.Chapter, encodeOutputChapter),
		Chapters: mapOutput(v.Chapters, encodeOutputChapter),
	}
}

func decodeOutputTitleAudio(v outputTitleAudio) core.TitleAudio {
	return core.TitleAudio{
		Chapter:  mapOutputPointer(v.Chapter, decodeOutputChapter),
		Chapters: mapOutput(v.Chapters, decodeOutputChapter),
	}
}

type outputTitleParent struct {
	BackdropPath string         `json:"backdropPath,omitzero"`
	UpdatedAt    time.Time      `json:"updatedAt,omitzero"`
	Key          core.RatingKey `json:"key,omitzero"`
	FacetID      string         `json:"facetId,omitzero"`
	Title        string         `json:"title,omitzero"`
	Role         core.MediaRole `json:"role,omitzero"`
	Index        int            `json:"index,omitzero"`
	IndexDisplay string         `json:"indexDisplay,omitzero"`
}

func encodeOutputTitleParent(v core.TitleParent) outputTitleParent { return outputTitleParent(v) }
func decodeOutputTitleParent(v outputTitleParent) core.TitleParent { return core.TitleParent(v) }

type outputMediaCredit struct {
	Name      string `json:"name,omitzero"`
	Role      string `json:"role,omitzero"`
	PersonID  string `json:"personId,omitzero"`
	TMDB      int64  `json:"tmdb,omitzero"`
	ThumbPath string `json:"thumbPath,omitzero"`
}

func encodeOutputMediaCredit(v core.MediaCredit) outputMediaCredit { return outputMediaCredit(v) }
func decodeOutputMediaCredit(v outputMediaCredit) core.MediaCredit { return core.MediaCredit(v) }

type outputTitleReading struct {
	Format string `json:"format,omitzero"`
	Pages  int    `json:"pages,omitzero"`
}

func encodeOutputTitleReading(v core.TitleReading) outputTitleReading { return outputTitleReading(v) }
func decodeOutputTitleReading(v outputTitleReading) core.TitleReading { return core.TitleReading(v) }

type outputTitleFact struct {
	Label string `json:"label,omitzero"`
	Value string `json:"value,omitzero"`
}

func encodeOutputTitleFact(v core.TitleFact) outputTitleFact { return outputTitleFact(v) }
func decodeOutputTitleFact(v outputTitleFact) core.TitleFact { return core.TitleFact(v) }

type outputEpisodeOrder struct {
	Source core.MetadataSourceID `json:"source,omitzero"`
	Kind   string                `json:"kind,omitzero"`
}

func encodeOutputEpisodeOrder(v core.EpisodeOrder) outputEpisodeOrder { return outputEpisodeOrder(v) }
func decodeOutputEpisodeOrder(v outputEpisodeOrder) core.EpisodeOrder { return core.EpisodeOrder(v) }

type outputPosterBrand struct {
	ID       int    `json:"id,omitzero"`
	Name     string `json:"name,omitzero"`
	LogoPath string `json:"logoPath,omitzero"`
}

func encodeOutputPosterBrand(v core.PosterBrand) outputPosterBrand { return outputPosterBrand(v) }
func decodeOutputPosterBrand(v outputPosterBrand) core.PosterBrand { return core.PosterBrand(v) }

type outputCreditPerson struct {
	TMDB      int64  `json:"tmdb,omitzero"`
	IMDB      string `json:"imdb,omitzero"`
	ID        string `json:"id,omitzero"`
	Name      string `json:"name,omitzero"`
	Role      string `json:"role,omitzero"`
	ThumbPath string `json:"thumbPath,omitzero"`
}

func encodeOutputCreditPerson(v core.Person) outputCreditPerson { return outputCreditPerson(v) }
func decodeOutputCreditPerson(v outputCreditPerson) core.Person { return core.Person(v) }

type outputTitle struct {
	Key                         core.RatingKey               `json:"key,omitzero"`
	Type                        core.MediaType               `json:"type,omitzero"`
	IDs                         outputIDs                    `json:"ids,omitzero"`
	ManualType                  string                       `json:"manualType,omitzero"`
	ManualSearch                string                       `json:"manualSearch,omitzero"`
	AwaitingEpisodeRelease      bool                         `json:"awaitingEpisodeRelease,omitzero"`
	SeasonSummaryOnly           bool                         `json:"seasonSummaryOnly,omitzero"`
	SeasonSummaryEpisodeCount   int                          `json:"seasonSummaryEpisodeCount,omitzero"`
	AttachedSource              bool                         `json:"attachedSource,omitzero"`
	ManualArtwork               int                          `json:"manualArtwork,omitzero"`
	KindLevel                   string                       `json:"kindLevel,omitzero"`
	KindLabel                   string                       `json:"kindLabel,omitzero"`
	ContentKind                 core.MediaType               `json:"contentKind,omitzero"`
	ItemRef                     core.ItemRef                 `json:"itemRef,omitzero"`
	LibraryID                   core.LibraryID               `json:"libraryID,omitzero"`
	TrackOrder                  string                       `json:"trackOrder,omitzero"`
	ItemIndex                   int                          `json:"itemIndex,omitzero"`
	OrderedList                 bool                         `json:"orderedList,omitzero"`
	StoredReleaseTimestamp      int64                        `json:"storedReleaseTimestamp,omitzero"`
	CatalogAddedAt              int64                        `json:"catalogAddedAt,omitzero"`
	PluginAddedAt               int64                        `json:"pluginAddedAt,omitzero"`
	KindLaunchable              bool                         `json:"kindLaunchable,omitzero"`
	KindPresentation            *outputKindTitlePresentation `json:"kindPresentation,omitzero"`
	LandscapeCard               bool                         `json:"landscapeCard,omitzero"`
	DateDisplay                 string                       `json:"dateDisplay,omitzero"`
	MBItemType                  string                       `json:"mBItemType,omitzero"`
	HomeVideo                   bool                         `json:"homeVideo,omitzero"`
	ParentKey                   core.RatingKey               `json:"parentKey,omitzero"`
	ParentTitle                 string                       `json:"parentTitle,omitzero"`
	Audio                       *outputTitleAudio            `json:"audio,omitzero"`
	SelfChild                   bool                         `json:"selfChild,omitzero"`
	LyricsDeclared              bool                         `json:"lyricsDeclared,omitzero"`
	MediaClass                  core.MediaClass              `json:"mediaClass,omitzero"`
	MediaRole                   core.MediaRole               `json:"mediaRole,omitzero"`
	RecordingID                 string                       `json:"recordingID,omitzero"`
	ReleaseGroupMBID            string                       `json:"releaseGroupMBID,omitzero"`
	ReleaseMBID                 string                       `json:"releaseMBID,omitzero"`
	IndexDisplay                string                       `json:"indexDisplay,omitzero"`
	Disc                        int                          `json:"disc,omitzero"`
	MediaParents                []outputTitleParent          `json:"mediaParents,omitzero"`
	MediaCredits                []outputMediaCredit          `json:"mediaCredits,omitzero"`
	MediaReading                *outputTitleReading          `json:"mediaReading,omitzero"`
	MediaFacts                  []outputTitleFact            `json:"mediaFacts,omitzero"`
	EpisodeOrder                outputEpisodeOrder           `json:"episodeOrder,omitzero"`
	EpisodeAirDate              time.Time                    `json:"episodeAirDate,omitzero"`
	ShowKey                     core.RatingKey               `json:"showKey,omitzero"`
	ShowIDs                     outputIDs                    `json:"showIds,omitzero"`
	ShowTitle                   string                       `json:"showTitle,omitzero"`
	ShowOriginalTitle           string                       `json:"showOriginalTitle,omitzero"`
	ShowEnglishTitle            string                       `json:"showEnglishTitle,omitzero"`
	ShowYear                    int                          `json:"showYear,omitzero"`
	SeasonTitle                 string                       `json:"seasonTitle,omitzero"`
	Season                      int                          `json:"season,omitzero"`
	Episode                     int                          `json:"episode,omitzero"`
	AbsoluteEpisode             int                          `json:"absoluteEpisode,omitzero"`
	ShowEpisodeCount            int                          `json:"showEpisodeCount,omitzero"`
	Title                       string                       `json:"title,omitzero"`
	OriginalTitle               string                       `json:"originalTitle,omitzero"`
	EnglishTitle                string                       `json:"englishTitle,omitzero"`
	SortTitle                   string                       `json:"sortTitle,omitzero"`
	Tagline                     string                       `json:"tagline,omitzero"`
	Summary                     string                       `json:"summary,omitzero"`
	Year                        int                          `json:"year,omitzero"`
	PrimaryReleased             time.Time                    `json:"primaryReleased,omitzero"`
	FirstPublicScreening        time.Time                    `json:"firstPublicScreening,omitzero"`
	HomeVideoReleased           time.Time                    `json:"homeVideoReleased,omitzero"`
	TheatricalReleaseKnown      bool                         `json:"theatricalReleaseKnown,omitzero"`
	YearSource                  string                       `json:"yearSource,omitzero"`
	Released                    time.Time                    `json:"released,omitzero"`
	AddedAt                     time.Time                    `json:"addedAt,omitzero"`
	LastAirDate                 time.Time                    `json:"lastAirDate,omitzero"`
	HomeReleaseChecked          bool                         `json:"homeReleaseChecked,omitzero"`
	HomeReleased                time.Time                    `json:"homeReleased,omitzero"`
	HomeReleaseFallbackAdmitted bool                         `json:"homeReleaseFallbackAdmitted,omitzero"`
	Runtime                     time.Duration                `json:"runtime,omitzero"`
	Status                      string                       `json:"status,omitzero"`
	Genres                      []string                     `json:"genres,omitzero"`
	Keywords                    []string                     `json:"keywords,omitzero"`
	AlternativeTitles           []string                     `json:"alternativeTitles,omitzero"`
	ShowAlternativeTitles       []string                     `json:"showAlternativeTitles,omitzero"`
	RemoteTrailerName           string                       `json:"remoteTrailerName,omitzero"`
	RemoteTrailerURL            string                       `json:"remoteTrailerURL,omitzero"`
	Studios                     []string                     `json:"studios,omitzero"`
	Countries                   []string                     `json:"countries,omitzero"`
	Language                    string                       `json:"language,omitzero"`
	SummaryLanguage             string                       `json:"summaryLanguage,omitzero"`
	TaglineLanguage             string                       `json:"taglineLanguage,omitzero"`
	ContentRating               string                       `json:"contentRating,omitzero"`
	ContentRatingSource         string                       `json:"contentRatingSource,omitzero"`
	ContentRatings              map[string]string            `json:"contentRatings,omitzero"`
	EnforcementRating           string                       `json:"enforcementRating,omitzero"`
	Adult                       bool                         `json:"adult,omitzero"`
	Rating                      float64                      `json:"rating,omitzero"`
	VoteCount                   int                          `json:"voteCount,omitzero"`
	Popularity                  float64                      `json:"popularity,omitzero"`
	SearchScore                 float64                      `json:"searchScore,omitzero"`
	SearchExactName             string                       `json:"searchExactName,omitzero"`
	PosterPath                  string                       `json:"posterPath,omitzero"`
	BackdropPath                string                       `json:"backdropPath,omitzero"`
	StillPath                   string                       `json:"stillPath,omitzero"`
	LogoPath                    string                       `json:"logoPath,omitzero"`
	ThumbPath                   string                       `json:"thumbPath,omitzero"`
	PosterBrand                 *outputPosterBrand           `json:"posterBrand,omitzero"`
	TitledBackdropPath          string                       `json:"titledBackdropPath,omitzero"`
	TitledBackdropLanguage      string                       `json:"titledBackdropLanguage,omitzero"`
	Cast                        []outputCreditPerson         `json:"cast,omitzero"`
	Directors                   []outputCreditPerson         `json:"directors,omitzero"`
	Writers                     []outputCreditPerson         `json:"writers,omitzero"`
	Crew                        []outputCreditPerson         `json:"crew,omitzero"`
	CollectionID                int64                        `json:"collectionId,omitzero"`
	CollectionName              string                       `json:"collectionName,omitzero"`
	ChildCount                  int                          `json:"childCount,omitzero"`
	LeafCount                   int                          `json:"leafCount,omitzero"`
	ChildCounts                 map[string]int               `json:"childCounts,omitzero"`
	PrimaryChildLevel           string                       `json:"primaryChildLevel,omitzero"`
	UpdatedAt                   time.Time                    `json:"updatedAt,omitzero"`
	LastViewedSortAt            int64                        `json:"lastViewedSortAt,omitzero"`
}

func encodeOutputTitle(v core.Title) outputTitle {
	return outputTitle{
		Key:                         v.Key,
		Type:                        v.Type,
		IDs:                         encodeOutputIDs(v.IDs),
		ManualType:                  v.ManualType,
		ManualSearch:                v.ManualSearch,
		AwaitingEpisodeRelease:      v.AwaitingEpisodeRelease,
		SeasonSummaryOnly:           v.SeasonSummaryOnly,
		SeasonSummaryEpisodeCount:   v.SeasonSummaryEpisodeCount,
		AttachedSource:              v.AttachedSource,
		ManualArtwork:               v.ManualArtwork,
		KindLevel:                   v.KindLevel,
		KindLabel:                   v.KindLabel,
		ContentKind:                 v.ContentKind,
		ItemRef:                     v.ItemRef,
		LibraryID:                   v.LibraryID,
		TrackOrder:                  v.TrackOrder,
		ItemIndex:                   v.ItemIndex,
		OrderedList:                 v.OrderedList,
		StoredReleaseTimestamp:      v.StoredReleaseTimestamp,
		CatalogAddedAt:              v.CatalogAddedAt,
		PluginAddedAt:               v.PluginAddedAt,
		KindLaunchable:              v.KindLaunchable,
		KindPresentation:            mapOutputPointer(v.KindPresentation, encodeOutputKindTitlePresentation),
		LandscapeCard:               v.LandscapeCard,
		DateDisplay:                 v.DateDisplay,
		MBItemType:                  v.MBItemType,
		HomeVideo:                   v.HomeVideo,
		ParentKey:                   v.ParentKey,
		ParentTitle:                 v.ParentTitle,
		Audio:                       mapOutputPointer(v.Audio, encodeOutputTitleAudio),
		SelfChild:                   v.SelfChild,
		LyricsDeclared:              v.LyricsDeclared,
		MediaClass:                  v.MediaClass,
		MediaRole:                   v.MediaRole,
		RecordingID:                 v.RecordingID,
		ReleaseGroupMBID:            v.ReleaseGroupMBID,
		ReleaseMBID:                 v.ReleaseMBID,
		IndexDisplay:                v.IndexDisplay,
		Disc:                        v.Disc,
		MediaParents:                mapOutput(v.MediaParents, encodeOutputTitleParent),
		MediaCredits:                mapOutput(v.MediaCredits, encodeOutputMediaCredit),
		MediaReading:                mapOutputPointer(v.MediaReading, encodeOutputTitleReading),
		MediaFacts:                  mapOutput(v.MediaFacts, encodeOutputTitleFact),
		EpisodeOrder:                encodeOutputEpisodeOrder(v.EpisodeOrder),
		EpisodeAirDate:              v.EpisodeAirDate,
		ShowKey:                     v.ShowKey,
		ShowIDs:                     encodeOutputIDs(v.ShowIDs),
		ShowTitle:                   v.ShowTitle,
		ShowOriginalTitle:           v.ShowOriginalTitle,
		ShowEnglishTitle:            v.ShowEnglishTitle,
		ShowYear:                    v.ShowYear,
		SeasonTitle:                 v.SeasonTitle,
		Season:                      v.Season,
		Episode:                     v.Episode,
		AbsoluteEpisode:             v.AbsoluteEpisode,
		ShowEpisodeCount:            v.ShowEpisodeCount,
		Title:                       v.Title,
		OriginalTitle:               v.OriginalTitle,
		EnglishTitle:                v.EnglishTitle,
		SortTitle:                   v.SortTitle,
		Tagline:                     v.Tagline,
		Summary:                     v.Summary,
		Year:                        v.Year,
		PrimaryReleased:             v.PrimaryReleased,
		FirstPublicScreening:        v.FirstPublicScreening,
		HomeVideoReleased:           v.HomeVideoReleased,
		TheatricalReleaseKnown:      v.TheatricalReleaseKnown,
		YearSource:                  v.YearSource,
		Released:                    v.Released,
		AddedAt:                     v.AddedAt,
		LastAirDate:                 v.LastAirDate,
		HomeReleaseChecked:          v.HomeReleaseChecked,
		HomeReleased:                v.HomeReleased,
		HomeReleaseFallbackAdmitted: v.HomeReleaseFallbackAdmitted,
		Runtime:                     v.Runtime,
		Status:                      v.Status,
		Genres:                      v.Genres,
		Keywords:                    v.Keywords,
		AlternativeTitles:           v.AlternativeTitles,
		ShowAlternativeTitles:       v.ShowAlternativeTitles,
		RemoteTrailerName:           v.RemoteTrailerName,
		RemoteTrailerURL:            v.RemoteTrailerURL,
		Studios:                     v.Studios,
		Countries:                   v.Countries,
		Language:                    v.Language,
		SummaryLanguage:             v.SummaryLanguage,
		TaglineLanguage:             v.TaglineLanguage,
		ContentRating:               v.ContentRating,
		ContentRatingSource:         v.ContentRatingSource,
		ContentRatings:              v.ContentRatings,
		EnforcementRating:           v.EnforcementRating,
		Adult:                       v.Adult,
		Rating:                      v.Rating,
		VoteCount:                   v.VoteCount,
		Popularity:                  v.Popularity,
		SearchScore:                 v.SearchScore,
		SearchExactName:             v.SearchExactName,
		PosterPath:                  v.PosterPath,
		BackdropPath:                v.BackdropPath,
		StillPath:                   v.StillPath,
		LogoPath:                    v.LogoPath,
		ThumbPath:                   v.ThumbPath,
		PosterBrand:                 mapOutputPointer(v.PosterBrand, encodeOutputPosterBrand),
		TitledBackdropPath:          v.TitledBackdropPath,
		TitledBackdropLanguage:      v.TitledBackdropLanguage,
		Cast:                        mapOutput(v.Cast, encodeOutputCreditPerson),
		Directors:                   mapOutput(v.Directors, encodeOutputCreditPerson),
		Writers:                     mapOutput(v.Writers, encodeOutputCreditPerson),
		Crew:                        mapOutput(v.Crew, encodeOutputCreditPerson),
		CollectionID:                v.CollectionID,
		CollectionName:              v.CollectionName,
		ChildCount:                  v.ChildCount,
		LeafCount:                   v.LeafCount,
		ChildCounts:                 v.ChildCounts,
		PrimaryChildLevel:           v.PrimaryChildLevel,
		UpdatedAt:                   v.UpdatedAt,
		LastViewedSortAt:            v.LastViewedSortAt,
	}
}

func decodeOutputTitle(v outputTitle) core.Title {
	return core.Title{
		Key:                         v.Key,
		Type:                        v.Type,
		IDs:                         decodeOutputIDs(v.IDs),
		ManualType:                  v.ManualType,
		ManualSearch:                v.ManualSearch,
		AwaitingEpisodeRelease:      v.AwaitingEpisodeRelease,
		SeasonSummaryOnly:           v.SeasonSummaryOnly,
		SeasonSummaryEpisodeCount:   v.SeasonSummaryEpisodeCount,
		AttachedSource:              v.AttachedSource,
		ManualArtwork:               v.ManualArtwork,
		KindLevel:                   v.KindLevel,
		KindLabel:                   v.KindLabel,
		ContentKind:                 v.ContentKind,
		ItemRef:                     v.ItemRef,
		LibraryID:                   v.LibraryID,
		TrackOrder:                  v.TrackOrder,
		ItemIndex:                   v.ItemIndex,
		OrderedList:                 v.OrderedList,
		StoredReleaseTimestamp:      v.StoredReleaseTimestamp,
		CatalogAddedAt:              v.CatalogAddedAt,
		PluginAddedAt:               v.PluginAddedAt,
		KindLaunchable:              v.KindLaunchable,
		KindPresentation:            mapOutputPointer(v.KindPresentation, decodeOutputKindTitlePresentation),
		LandscapeCard:               v.LandscapeCard,
		DateDisplay:                 v.DateDisplay,
		MBItemType:                  v.MBItemType,
		HomeVideo:                   v.HomeVideo,
		ParentKey:                   v.ParentKey,
		ParentTitle:                 v.ParentTitle,
		Audio:                       mapOutputPointer(v.Audio, decodeOutputTitleAudio),
		SelfChild:                   v.SelfChild,
		LyricsDeclared:              v.LyricsDeclared,
		MediaClass:                  v.MediaClass,
		MediaRole:                   v.MediaRole,
		RecordingID:                 v.RecordingID,
		ReleaseGroupMBID:            v.ReleaseGroupMBID,
		ReleaseMBID:                 v.ReleaseMBID,
		IndexDisplay:                v.IndexDisplay,
		Disc:                        v.Disc,
		MediaParents:                mapOutput(v.MediaParents, decodeOutputTitleParent),
		MediaCredits:                mapOutput(v.MediaCredits, decodeOutputMediaCredit),
		MediaReading:                mapOutputPointer(v.MediaReading, decodeOutputTitleReading),
		MediaFacts:                  mapOutput(v.MediaFacts, decodeOutputTitleFact),
		EpisodeOrder:                decodeOutputEpisodeOrder(v.EpisodeOrder),
		EpisodeAirDate:              v.EpisodeAirDate,
		ShowKey:                     v.ShowKey,
		ShowIDs:                     decodeOutputIDs(v.ShowIDs),
		ShowTitle:                   v.ShowTitle,
		ShowOriginalTitle:           v.ShowOriginalTitle,
		ShowEnglishTitle:            v.ShowEnglishTitle,
		ShowYear:                    v.ShowYear,
		SeasonTitle:                 v.SeasonTitle,
		Season:                      v.Season,
		Episode:                     v.Episode,
		AbsoluteEpisode:             v.AbsoluteEpisode,
		ShowEpisodeCount:            v.ShowEpisodeCount,
		Title:                       v.Title,
		OriginalTitle:               v.OriginalTitle,
		EnglishTitle:                v.EnglishTitle,
		SortTitle:                   v.SortTitle,
		Tagline:                     v.Tagline,
		Summary:                     v.Summary,
		Year:                        v.Year,
		PrimaryReleased:             v.PrimaryReleased,
		FirstPublicScreening:        v.FirstPublicScreening,
		HomeVideoReleased:           v.HomeVideoReleased,
		TheatricalReleaseKnown:      v.TheatricalReleaseKnown,
		YearSource:                  v.YearSource,
		Released:                    v.Released,
		AddedAt:                     v.AddedAt,
		LastAirDate:                 v.LastAirDate,
		HomeReleaseChecked:          v.HomeReleaseChecked,
		HomeReleased:                v.HomeReleased,
		HomeReleaseFallbackAdmitted: v.HomeReleaseFallbackAdmitted,
		Runtime:                     v.Runtime,
		Status:                      v.Status,
		Genres:                      v.Genres,
		Keywords:                    v.Keywords,
		AlternativeTitles:           v.AlternativeTitles,
		ShowAlternativeTitles:       v.ShowAlternativeTitles,
		RemoteTrailerName:           v.RemoteTrailerName,
		RemoteTrailerURL:            v.RemoteTrailerURL,
		Studios:                     v.Studios,
		Countries:                   v.Countries,
		Language:                    v.Language,
		SummaryLanguage:             v.SummaryLanguage,
		TaglineLanguage:             v.TaglineLanguage,
		ContentRating:               v.ContentRating,
		ContentRatingSource:         v.ContentRatingSource,
		ContentRatings:              v.ContentRatings,
		EnforcementRating:           v.EnforcementRating,
		Adult:                       v.Adult,
		Rating:                      v.Rating,
		VoteCount:                   v.VoteCount,
		Popularity:                  v.Popularity,
		SearchScore:                 v.SearchScore,
		SearchExactName:             v.SearchExactName,
		PosterPath:                  v.PosterPath,
		BackdropPath:                v.BackdropPath,
		StillPath:                   v.StillPath,
		LogoPath:                    v.LogoPath,
		ThumbPath:                   v.ThumbPath,
		PosterBrand:                 mapOutputPointer(v.PosterBrand, decodeOutputPosterBrand),
		TitledBackdropPath:          v.TitledBackdropPath,
		TitledBackdropLanguage:      v.TitledBackdropLanguage,
		Cast:                        mapOutput(v.Cast, decodeOutputCreditPerson),
		Directors:                   mapOutput(v.Directors, decodeOutputCreditPerson),
		Writers:                     mapOutput(v.Writers, decodeOutputCreditPerson),
		Crew:                        mapOutput(v.Crew, decodeOutputCreditPerson),
		CollectionID:                v.CollectionID,
		CollectionName:              v.CollectionName,
		ChildCount:                  v.ChildCount,
		LeafCount:                   v.LeafCount,
		ChildCounts:                 v.ChildCounts,
		PrimaryChildLevel:           v.PrimaryChildLevel,
		UpdatedAt:                   v.UpdatedAt,
		LastViewedSortAt:            v.LastViewedSortAt,
	}
}

type outputCollection struct {
	Folder              string         `json:"folder,omitzero"`
	RankedTop10         bool           `json:"rankedTop10,omitzero"`
	PreviewOnFocus      bool           `json:"previewOnFocus,omitzero"`
	Key                 core.RatingKey `json:"key,omitzero"`
	Title               string         `json:"title,omitzero"`
	SortTitle           string         `json:"sortTitle,omitzero"`
	Summary             string         `json:"summary,omitzero"`
	Kind                string         `json:"kind,omitzero"`
	Type                core.MediaType `json:"type,omitzero"`
	Filter              *outputFilter  `json:"filter,omitzero"`
	Sort                core.SortOrder `json:"sort,omitzero"`
	OwnerUserID         int64          `json:"ownerUserId,omitzero"`
	PosterPath          string         `json:"posterPath,omitzero"`
	BackdropPath        string         `json:"backdropPath,omitzero"`
	ChildCount          int            `json:"childCount,omitzero"`
	LogoPath            string         `json:"logoPath,omitzero"`
	BrandColor          string         `json:"brandColor,omitzero"`
	LogoIsWordmark      bool           `json:"logoIsWordmark,omitzero"`
	Upcoming            bool           `json:"upcoming,omitzero"`
	UpdatedAt           time.Time      `json:"updatedAt,omitzero"`
	MemberLimit         int            `json:"memberLimit,omitzero"`
	MembershipRevision  string         `json:"membershipRevision,omitzero"`
	CreatedAt           time.Time      `json:"createdAt,omitzero"`
	GeneratedPoster     bool           `json:"generatedPoster,omitzero"`
	NetworkFallbackLogo string         `json:"networkFallbackLogo,omitzero"`
}

func encodeOutputCollection(v core.Collection) outputCollection {
	return outputCollection{
		Folder:              v.Folder,
		RankedTop10:         v.RankedTop10,
		PreviewOnFocus:      v.PreviewOnFocus,
		Key:                 v.Key,
		Title:               v.Title,
		SortTitle:           v.SortTitle,
		Summary:             v.Summary,
		Kind:                v.Kind,
		Type:                v.Type,
		Filter:              mapOutputPointer(v.Filter, encodeOutputFilter),
		Sort:                v.Sort,
		OwnerUserID:         v.OwnerUserID,
		PosterPath:          v.PosterPath,
		BackdropPath:        v.BackdropPath,
		ChildCount:          v.ChildCount,
		LogoPath:            v.LogoPath,
		BrandColor:          v.BrandColor,
		LogoIsWordmark:      v.LogoIsWordmark,
		Upcoming:            v.Upcoming,
		UpdatedAt:           v.UpdatedAt,
		MemberLimit:         v.MemberLimit,
		MembershipRevision:  v.MembershipRevision,
		CreatedAt:           v.CreatedAt,
		GeneratedPoster:     v.GeneratedPoster,
		NetworkFallbackLogo: v.NetworkFallbackLogo,
	}
}

func decodeOutputCollection(v outputCollection) core.Collection {
	return core.Collection{
		Folder:              v.Folder,
		RankedTop10:         v.RankedTop10,
		PreviewOnFocus:      v.PreviewOnFocus,
		Key:                 v.Key,
		Title:               v.Title,
		SortTitle:           v.SortTitle,
		Summary:             v.Summary,
		Kind:                v.Kind,
		Type:                v.Type,
		Filter:              mapOutputPointer(v.Filter, decodeOutputFilter),
		Sort:                v.Sort,
		OwnerUserID:         v.OwnerUserID,
		PosterPath:          v.PosterPath,
		BackdropPath:        v.BackdropPath,
		ChildCount:          v.ChildCount,
		LogoPath:            v.LogoPath,
		BrandColor:          v.BrandColor,
		LogoIsWordmark:      v.LogoIsWordmark,
		Upcoming:            v.Upcoming,
		UpdatedAt:           v.UpdatedAt,
		MemberLimit:         v.MemberLimit,
		MembershipRevision:  v.MembershipRevision,
		CreatedAt:           v.CreatedAt,
		GeneratedPoster:     v.GeneratedPoster,
		NetworkFallbackLogo: v.NetworkFallbackLogo,
	}
}

type outputMessage struct {
	Source string            `json:"source"`
	Args   map[string]string `json:"args,omitempty"`
}

func encodeOutputMessage(v rowtext.Message) outputMessage { return outputMessage(v) }
func decodeOutputMessage(v outputMessage) rowtext.Message { return rowtext.Message(v) }

type outputHub struct {
	TitleMessage     *outputMessage            `json:"titleMessage,omitzero"`
	RankedTop10      bool                      `json:"rankedTop10,omitzero"`
	ID               string                    `json:"id,omitzero"`
	Title            string                    `json:"title,omitzero"`
	Type             core.MediaType            `json:"type,omitzero"`
	Context          string                    `json:"context,omitzero"`
	Style            string                    `json:"style,omitzero"`
	PreviewOnFocus   bool                      `json:"previewOnFocus,omitzero"`
	Promoted         bool                      `json:"promoted,omitzero"`
	Items            []outputTitle             `json:"items,omitzero"`
	Collections      []outputCollection        `json:"collections,omitzero"`
	More             bool                      `json:"more,omitzero"`
	Key              core.RatingKey            `json:"key,omitzero"`
	ItemCount        int                       `json:"itemCount,omitzero"`
	Backfill         []outputTitle             `json:"backfill,omitzero"`
	ItemBadges       map[core.RatingKey]string `json:"itemBadges,omitzero"`
	CollectionEdited bool                      `json:"collectionEdited,omitzero"`
}

func encodeOutputHub(v core.Hub) outputHub {
	return outputHub{
		TitleMessage:     mapOutputPointer(v.TitleMessage, encodeOutputMessage),
		RankedTop10:      v.RankedTop10,
		ID:               v.ID,
		Title:            v.Title,
		Type:             v.Type,
		Context:          v.Context,
		Style:            v.Style,
		PreviewOnFocus:   v.PreviewOnFocus,
		Promoted:         v.Promoted,
		Items:            mapOutput(v.Items, encodeOutputTitle),
		Collections:      mapOutput(v.Collections, encodeOutputCollection),
		More:             v.More,
		Key:              v.Key,
		ItemCount:        v.ItemCount,
		Backfill:         mapOutput(v.Backfill, encodeOutputTitle),
		ItemBadges:       v.ItemBadges,
		CollectionEdited: v.CollectionEdited,
	}
}

func decodeOutputHub(v outputHub) core.Hub {
	return core.Hub{
		TitleMessage:     mapOutputPointer(v.TitleMessage, decodeOutputMessage),
		RankedTop10:      v.RankedTop10,
		ID:               v.ID,
		Title:            v.Title,
		Type:             v.Type,
		Context:          v.Context,
		Style:            v.Style,
		PreviewOnFocus:   v.PreviewOnFocus,
		Promoted:         v.Promoted,
		Items:            mapOutput(v.Items, decodeOutputTitle),
		Collections:      mapOutput(v.Collections, decodeOutputCollection),
		More:             v.More,
		Key:              v.Key,
		ItemCount:        v.ItemCount,
		Backfill:         mapOutput(v.Backfill, decodeOutputTitle),
		ItemBadges:       v.ItemBadges,
		CollectionEdited: v.CollectionEdited,
	}
}

type outputScopedCollectionItems struct {
	Titles    []outputTitle                       `json:"titles,omitzero"`
	Libraries map[core.LibraryID][]core.RatingKey `json:"libraries,omitzero"`
}

func encodeOutputScopedCollectionItems(v core.ScopedCollectionItems) outputScopedCollectionItems {
	return outputScopedCollectionItems{
		Titles:    mapOutput(v.Titles, encodeOutputTitle),
		Libraries: v.Libraries,
	}
}

func decodeOutputScopedCollectionItems(v outputScopedCollectionItems) core.ScopedCollectionItems {
	return core.ScopedCollectionItems{
		Titles:    mapOutput(v.Titles, decodeOutputTitle),
		Libraries: v.Libraries,
	}
}

type outputCollectionRow struct {
	Hub          outputHub                    `json:"hub,omitzero"`
	CollectionID string                       `json:"collectionId,omitzero"`
	Scoped       *outputScopedCollectionItems `json:"scoped,omitzero"`
	Refresh      core.RowRefreshOutcome       `json:"refresh,omitzero"`
}

func encodeOutputCollectionRow(v core.CollectionRow) outputCollectionRow {
	return outputCollectionRow{
		Hub:          encodeOutputHub(v.Hub),
		CollectionID: v.CollectionID,
		Scoped:       mapOutputPointer(v.Scoped, encodeOutputScopedCollectionItems),
		Refresh:      v.Refresh,
	}
}

func decodeOutputCollectionRow(v outputCollectionRow) core.CollectionRow {
	return core.CollectionRow{
		Hub:          decodeOutputHub(v.Hub),
		CollectionID: v.CollectionID,
		Scoped:       mapOutputPointer(v.Scoped, decodeOutputScopedCollectionItems),
		Refresh:      v.Refresh,
	}
}

type outputTasteOverride struct {
	Kind   string  `json:"kind,omitzero"`
	Value  string  `json:"value,omitzero"`
	Weight float64 `json:"weight,omitzero"`
}

func encodeOutputTasteOverride(v core.TasteOverride) outputTasteOverride {
	return outputTasteOverride(v)
}
func decodeOutputTasteOverride(v outputTasteOverride) core.TasteOverride {
	return core.TasteOverride(v)
}

type outputTasteHabits struct {
	WeeknightMinutes float64 `json:"weeknightMinutes,omitzero"`
	WeekendMinutes   float64 `json:"weekendMinutes,omitzero"`
	PreferredDevice  string  `json:"preferredDevice,omitzero"`
	BingeScore       float64 `json:"bingeScore,omitzero"`
	RewatchScore     float64 `json:"rewatchScore,omitzero"`
	PeakHours        []int   `json:"peakHours,omitzero"`
}

func encodeOutputTasteHabits(v core.TasteHabits) outputTasteHabits { return outputTasteHabits(v) }
func decodeOutputTasteHabits(v outputTasteHabits) core.TasteHabits { return core.TasteHabits(v) }
