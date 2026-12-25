package frontend

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"golang.org/x/text/language"
)

type IndexersPausedError = core.IndexersPausedError
type NoProfileReleaseError = core.NoProfileReleaseError

const PlaybackCapacityCode = "playback_capacity"

var playbackErrorLocaleMatcher = language.NewMatcher([]language.Tag{
	language.English, language.German, language.Spanish, language.French, language.Italian,
	language.Japanese, language.Korean, language.Dutch, language.MustParse("nb"), language.Polish,
	language.MustParse("pt-BR"), language.Russian, language.Swedish, language.Turkish,
	language.Ukrainian, language.SimplifiedChinese, language.TraditionalChinese,
	language.Danish, language.Finnish, language.Czech,
})

// The order matches playbackErrorLocaleMatcher.
var viewerPlaybackText = [...]struct{ unavailable, version, streamLimit string }{
	{"This title can't play right now. Try again in a few minutes.", "This version can't play right now. Pick another version.", "Too many streams are playing right now. Stop one to watch this."},
	{"Dieser Titel kann gerade nicht abgespielt werden. Versuche es in ein paar Minuten erneut.", "Diese Version kann gerade nicht abgespielt werden. Wähle eine andere Version.", "Gerade laufen zu viele Streams. Beende einen, um diesen Titel anzusehen."},
	{"Este título no se puede reproducir ahora. Inténtalo de nuevo en unos minutos.", "Esta versión no se puede reproducir ahora. Elige otra versión.", "Hay demasiadas reproducciones a la vez. Detén una para ver este título."},
	{"Ce titre ne peut pas être lu pour le moment. Réessaie dans quelques minutes.", "Cette version ne peut pas être lue pour le moment. Choisis une autre version.", "Trop de lectures sont en cours. Arrête-en une pour regarder ce titre."},
	{"Non è possibile riprodurre questo titolo al momento. Riprova tra qualche minuto.", "Non è possibile riprodurre questa versione al momento. Scegline un’altra.", "Ci sono troppe riproduzioni in corso. Interrompine una per guardare questo titolo."},
	{"現在このタイトルを再生できません。数分後にもう一度お試しください。", "現在このバージョンを再生できません。別のバージョンを選んでください。", "同時に再生している番組が多すぎます。このタイトルを見るには、別の再生を停止してください。"},
	{"지금은 이 제목을 재생할 수 없습니다. 잠시 후 다시 시도하세요.", "지금은 이 버전을 재생할 수 없습니다. 다른 버전을 선택하세요.", "동시에 재생 중인 영상이 너무 많습니다. 이 영상을 보려면 다른 재생을 하나 중지하세요."},
	{"Deze titel kan nu niet worden afgespeeld. Probeer het over een paar minuten opnieuw.", "Deze versie kan nu niet worden afgespeeld. Kies een andere versie.", "Er worden te veel streams tegelijk afgespeeld. Stop er een om dit te bekijken."},
	{"Denne tittelen kan ikke spilles av akkurat nå. Prøv igjen om noen minutter.", "Denne versjonen kan ikke spilles av akkurat nå. Velg en annen versjon.", "For mange strømmer spilles av samtidig. Stopp én for å se denne tittelen."},
	{"Nie można teraz odtworzyć tego tytułu. Spróbuj ponownie za kilka minut.", "Nie można teraz odtworzyć tej wersji. Wybierz inną wersję.", "Za dużo materiałów jest odtwarzanych jednocześnie. Zatrzymaj jeden z nich, aby obejrzeć ten tytuł."},
	{"Não é possível reproduzir este título agora. Tente novamente em alguns minutos.", "Não é possível reproduzir esta versão agora. Escolha outra versão.", "Há muitas reproduções ao mesmo tempo. Pare uma para assistir a este título."},
	{"Сейчас это видео нельзя воспроизвести. Повторите попытку через несколько минут.", "Сейчас эту версию нельзя воспроизвести. Выберите другую версию.", "Сейчас одновременно воспроизводится слишком много видео. Остановите одно, чтобы посмотреть это."},
	{"Den här titeln kan inte spelas just nu. Försök igen om några minuter.", "Den här versionen kan inte spelas just nu. Välj en annan version.", "För många strömmar spelas samtidigt. Stoppa en för att titta på den här titeln."},
	{"Bu içerik şu anda oynatılamıyor. Birkaç dakika sonra tekrar deneyin.", "Bu sürüm şu anda oynatılamıyor. Başka bir sürüm seçin.", "Aynı anda çok fazla yayın oynatılıyor. Bunu izlemek için birini durdurun."},
	{"Зараз цей матеріал не можна відтворити. Спробуйте ще раз за кілька хвилин.", "Зараз цю версію не можна відтворити. Виберіть іншу версію.", "Одночасно відтворюється забагато відео. Зупиніть одне, щоб переглянути це."},
	{"此内容暂时无法播放。请几分钟后重试。", "此版本暂时无法播放。请选择其他版本。", "同时播放的内容太多。请停止其中一个，再观看此内容。"},
	{"此內容暫時無法播放。請幾分鐘後再試。", "此版本暫時無法播放。請選擇其他版本。", "同時播放的內容太多。請停止其中一個，再觀看此內容。"},
	{"Denne titel kan ikke afspilles lige nu. Prøv igen om et par minutter.", "Denne version kan ikke afspilles lige nu. Vælg en anden version.", "Der afspilles for mange streams samtidig. Stop én for at se denne titel."},
	{"Tätä nimikettä ei voi toistaa juuri nyt. Yritä uudelleen muutaman minuutin kuluttua.", "Tätä versiota ei voi toistaa juuri nyt. Valitse toinen versio.", "Liian monta videota toistetaan samaan aikaan. Lopeta yksi toisto, niin voit katsoa tämän."},
	{"Tento titul teď nelze přehrát. Zkuste to znovu za několik minut.", "Tuto verzi teď nelze přehrát. Vyberte jinou verzi.", "Přehrává se příliš mnoho videí najednou. Jedno zastavte, abyste mohli sledovat tento titul."},
}

func PlaybackUnavailableMessage(languages ...string) string {
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	return viewerPlaybackText[locale].unavailable
}

// NoCopyFoundMessage is for a title that nothing here can deliver. Trying again
// would not help.
func NoCopyFoundMessage(languages ...string) string {
	message := core.ErrNoCopyFound.Error()
	return rowtext.Label(message).Render(rowtext.Locale(languages...), message)
}

// PlaybackStreamLimitMessage tells the viewer how to free a playback slot.
func PlaybackStreamLimitMessage(languages ...string) string {
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	return viewerPlaybackText[locale].streamLimit
}

func IndexersPausedMessage(err error, languages ...string) string {
	var paused *core.IndexersPausedError
	if errors.As(err, &paused) {
		return PlaybackUnavailableMessage(languages...)
	}
	return ""
}

// PlaybackSourceCoolingDown lets client adapters skip duplicate failure logs.
func PlaybackSourceCoolingDown(err error) bool {
	return !core.SourceRetryAt(err).IsZero()
}

func PlaybackSourceProblemText(err error, languages ...string) string {
	_, _, message := PlaybackSourceProblem(err, languages...)
	return message
}

// Retry wording is ordered by playbackErrorLocaleMatcher.
var playbackRetryText = [...]string{
	"This title can't play right now. Try again in about %d min.",
	"Dieser Titel kann gerade nicht abgespielt werden. Versuche es in etwa %d Min. erneut.",
	"Este título no se puede reproducir ahora. Inténtalo de nuevo en unos %d min.",
	"Ce titre ne peut pas être lu pour le moment. Réessaie dans environ %d min.",
	"Non è possibile riprodurre questo titolo al momento. Riprova tra circa %d min.",
	"現在このタイトルを再生できません。約%d分後にもう一度お試しください。",
	"지금은 이 제목을 재생할 수 없습니다. 약 %d분 후 다시 시도하세요.",
	"Deze titel kan nu niet worden afgespeeld. Probeer het over ongeveer %d min. opnieuw.",
	"Denne tittelen kan ikke spilles av akkurat nå. Prøv igjen om ca. %d min.",
	"Nie można teraz odtworzyć tego tytułu. Spróbuj ponownie za około %d min.",
	"Não é possível reproduzir este título agora. Tente novamente em cerca de %d min.",
	"Сейчас это видео нельзя воспроизвести. Повторите попытку примерно через %d мин.",
	"Den här titeln kan inte spelas just nu. Försök igen om ca %d min.",
	"Bu içerik şu anda oynatılamıyor. Yaklaşık %d dk. sonra tekrar deneyin.",
	"Зараз цей матеріал не можна відтворити. Спробуйте ще раз приблизно через %d хв.",
	"此内容暂时无法播放。请约 %d 分钟后重试。",
	"此內容暫時無法播放。請約 %d 分鐘後再試。",
	"Denne titel kan ikke afspilles lige nu. Prøv igen om ca. %d min.",
	"Tätä nimikettä ei voi toistaa juuri nyt. Yritä uudelleen noin %d min kuluttua.",
	"Tento titul teď nelze přehrát. Zkuste to znovu asi za %d min.",
}

// PlaybackSourceProblem maps internal causes to viewer messages and media response status.
func PlaybackSourceProblem(err error, languages ...string) (code string, status int, message string) {
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	text := viewerPlaybackText[locale]
	if delay := time.Until(core.SourceRetryAt(err)); delay > 0 {
		if core.SourceRetryAssumed(err) {
			return "playback_unavailable", http.StatusServiceUnavailable, text.unavailable
		}
		minutes := (delay + time.Minute - 1) / time.Minute
		return "playback_unavailable", http.StatusServiceUnavailable, fmt.Sprintf(playbackRetryText[locale], minutes)
	}
	var pin *core.PinnedReleaseError
	var noMatch *core.NoProfileReleaseError
	var paused *core.IndexersPausedError
	var throttled *core.DebridThrottleError
	var picked *core.PickedVersionError
	var limit *core.ServerStreamLimitError
	var uncached *core.UncachedError
	var recording *core.RecordingNodeOfflineError
	switch {
	case errors.As(err, &recording):
		message := core.RecordingNodeOfflineMessage
		fallback := strings.ReplaceAll(message, "{node}", recording.Node)
		return "recording_unavailable", http.StatusServiceUnavailable, rowtext.Template(message, "node", recording.Node).Render(rowtext.Locale(languages...), fallback)
	case errors.Is(err, core.ErrSourceAuth):
		return "playback_unavailable", http.StatusServiceUnavailable, text.unavailable
	case errors.Is(err, core.ErrUnreleased):
		return "title_unreleased", http.StatusConflict, unreleasedMessage(err, locale)
	case errors.As(err, &pin):
		return "version_unavailable", http.StatusUnprocessableEntity, text.version
	case errors.As(err, &picked), errors.Is(err, core.ErrVersionUnavailable):
		return "version_unavailable", http.StatusConflict, text.version
	case errors.As(err, &limit) && limit.UsenetConnectionsPerStream > 0:
		return PlaybackCapacityCode, http.StatusTooManyRequests, text.streamLimit
	case errors.As(err, &noMatch):
		return "playback_unavailable", http.StatusNotFound, text.unavailable
	case errors.As(err, &paused):
		return "playback_unavailable", http.StatusServiceUnavailable, text.unavailable
	case errors.As(err, &throttled), errors.Is(err, core.ErrBudgetExhausted):
		return "playback_unavailable", http.StatusTooManyRequests, text.unavailable
	case errors.Is(err, core.ErrTrackNotInRelease):
		message := core.TrackNotInReleaseMessage
		return "track_not_in_release", http.StatusUnprocessableEntity, rowtext.Template(message).Render(rowtext.Locale(languages...), message)
	case errors.Is(err, core.ErrNoCopyFound):
		message := core.ErrNoCopyFound.Error()
		return "not_available", http.StatusNotFound, rowtext.Label(message).Render(rowtext.Locale(languages...), message)
	case errors.Is(err, core.ErrWrongContent):
		message := core.CopyTitleMismatchMessage
		return "version_unavailable", http.StatusUnprocessableEntity, rowtext.Label(message).Render(rowtext.Locale(languages...), message)
	case errors.As(err, &uncached) && !errors.Is(err, core.ErrDownloadQueued) &&
		!errors.Is(err, core.ErrDownloadRefused) && !errors.Is(err, core.ErrPreparing):
		message := core.CopyNotReadyMessage
		return "playback_unavailable", http.StatusNotFound, rowtext.Label(message).Render(rowtext.Locale(languages...), message)
	case errors.Is(err, core.ErrDebridAddPaced), errors.Is(err, core.ErrPlaybackSourceTimeout):
		message := core.CopyCheckTimeoutMessage
		return "playback_unavailable", http.StatusServiceUnavailable, rowtext.Label(message).Render(rowtext.Locale(languages...), message)
	case errors.Is(err, core.ErrKindCandidatesRejected), errors.Is(err, core.ErrArchiveUnstreamable),
		errors.Is(err, core.ErrReleaseRejected), errors.Is(err, core.ErrArticleMissing), errors.Is(err, core.ErrArticleCorrupt):
		return "playback_unavailable", http.StatusUnprocessableEntity, text.unavailable
	}
	return "", 0, ""
}

// WritePlaybackSourceProblem serves the shared source diagnostic for media
// protocols with plain-text playback errors.
func WritePlaybackSourceProblem(w http.ResponseWriter, err error, languages ...string) bool {
	code, status, msg := PlaybackSourceProblem(err, languages...)
	if msg == "" {
		return false
	}
	w.Header().Set("X-Ether-Media-Error", code)
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, msg, status)
	return true
}

// WriteAppConnectionError reports admission failures before media headers are sent.
func WriteAppConnectionError(w http.ResponseWriter, r *http.Request, err error) {
	if WritePlaybackPending(w, err, r.Header.Get("Accept-Language")) || WritePlaybackSourceProblem(w, err, r.Header.Get("Accept-Language")) {
		return
	}
	var reqLang *RequiredAudioLanguageError
	if errors.As(err, &reqLang) {
		http.Error(w, reqLang.Error(), http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	status := http.StatusServiceUnavailable
	switch {
	case errors.Is(err, ErrUnauthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, ErrStreamLimit):
		status = http.StatusTooManyRequests
	}
	http.Error(w, "Playback unavailable", status)
}
