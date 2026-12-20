package javdb

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gocolly/colly/v2"
	"golang.org/x/text/language"

	"github.com/metatube-community/metatube-sdk-go/common/fetch"
	"github.com/metatube-community/metatube-sdk-go/common/parser"
	"github.com/metatube-community/metatube-sdk-go/model"
	"github.com/metatube-community/metatube-sdk-go/provider"
	"github.com/metatube-community/metatube-sdk-go/provider/internal/scraper"
)

var (
	_ provider.MovieProvider = (*JavDB)(nil)
	_ provider.MovieSearcher = (*JavDB)(nil)
	_ provider.Fetcher       = (*JavDB)(nil)
)

const (
	Name = "JavDB"
	// Priority 994 places JavDB below the dedicated sources - the FC2 family
	// (998-1000) and JavBus (995) - and on the same tier as JAV321, which is
	// also 994. Both are general purpose databases of equal standing, so they
	// share a tier deliberately; a deployment that wants a strict order can
	// reorder them without touching either provider.
	Priority = 1000 - 6
)

const (
	// baseURL is the public site, used for the provider's URL() and for the
	// Homepage of every result.
	baseURL = "https://javdb.com/"
	// moviePageURL addresses a movie by its internal id.
	moviePageURL = "https://javdb.com/v/%s"
)

// movieIDPattern matches the opaque internal ids JavDB uses in its URLs, such
// as "82BkzE". digitsPattern matches a plain digit run, which is always a
// printed number rather than an internal id and must take the search path.
var (
	movieIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{5,9}$`)
	digitsPattern  = regexp.MustCompile(`^[0-9]+$`)
)

// JavDB reads the public JSON API that the JavDB mobile app talks to.
//
// Fetcher is embedded so the MetaTube image proxy downloads covers with a
// javdb.com Referer. The plain image CDN rejects some of those requests
// (small covers in particular) when the Referer is missing.
type JavDB struct {
	*fetch.Fetcher
	*scraper.Scraper
}

// New returns a new JavDB provider.
func New() *JavDB {
	javdb := &JavDB{
		Fetcher: fetch.Default(&fetch.Config{Referer: baseURL}),
		Scraper: scraper.NewDefaultScraper(Name, baseURL, Priority, language.Japanese),
	}
	// The prefix loader is process-wide: the first provider created serves
	// every later rewrite. Signing does not depend on per-instance state.
	ensureWebImageLoader(javdb.fetchWebImagePrefix)
	return javdb
}

// looksLikeMovieID reports whether id addresses a movie directly, as opposed
// to being a printed number that has to be resolved through a search first.
func looksLikeMovieID(id string) bool {
	return movieIDPattern.MatchString(id) && !digitsPattern.MatchString(id)
}

// NormalizeMovieID trims the id. Both internal ids ("82BkzE", case sensitive)
// and printed numbers ("FC2-4925979", "SONE-123") are accepted here; the
// distinction is made in GetMovieInfoByID.
func (javdb *JavDB) NormalizeMovieID(id string) string {
	return strings.TrimSpace(id)
}

// ParseMovieIDFromURL parses the internal movie id from a javdb.com URL, e.g.
// https://javdb.com/v/82BkzE.
func (javdb *JavDB) ParseMovieIDFromURL(rawURL string) (string, error) {
	homepage, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	switch id := path.Base(strings.TrimSuffix(homepage.Path, "/")); id {
	case "", ".", "/":
		return "", nil
	default:
		return id, nil
	}
}

// GetMovieInfoByURL impls MovieProvider.GetMovieInfoByURL.
func (javdb *JavDB) GetMovieInfoByURL(rawURL string) (info *model.MovieInfo, err error) {
	id, err := javdb.ParseMovieIDFromURL(rawURL)
	if err != nil {
		return nil, err
	}
	if id == "" {
		return nil, provider.ErrInvalidURL
	}
	return javdb.GetMovieInfoByID(id)
}

// GetMovieInfoByID impls MovieProvider.GetMovieInfoByID.
//
// An internal id is fetched directly. Anything else is treated as a printed
// number and resolved through the search endpoint first, because the detail
// endpoint only accepts internal ids.
func (javdb *JavDB) GetMovieInfoByID(id string) (*model.MovieInfo, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, provider.ErrInvalidID
	}
	if looksLikeMovieID(id) {
		if info, err := javdb.getMovieInfoByMovieID(id); err == nil {
			return info, nil
		}
	}
	movieID, err := javdb.resolveMovieID(id)
	if err != nil {
		return nil, err
	}
	return javdb.getMovieInfoByMovieID(movieID)
}

// getMovieInfoByMovieID fetches and maps the detail endpoint for an internal
// JavDB movie id.
func (javdb *JavDB) getMovieInfoByMovieID(movieID string) (info *model.MovieInfo, err error) {
	c := javdb.ClonedCollector()

	c.OnResponse(func(r *colly.Response) {
		err = nil // a replayed request must not inherit the previous attempt's error
		var resp movieResponse
		if e := json.Unmarshal(r.Body, &resp); e != nil {
			err = fmt.Errorf("javdb: failed to parse the movie response: %w", e)
			return
		}
		// Failures are delivered as HTTP 200 with success 0.
		if !bool(resp.Success) && resp.Action != "" {
			err = resp.apiError()
			return
		}
		if resp.Data.Movie == nil {
			err = provider.ErrInfoNotFound
			return
		}
		// App CDN URLs are encrypted; rewrite them before mapping so Emby
		// receives a plain JPEG address.
		rewriteMovieImages(resp.Data.Movie)
		info, err = buildMovieInfo(resp.Data.Movie)
	})

	c.OnError(func(r *colly.Response, _ error) {
		if r == nil {
			return
		}
		switch r.StatusCode {
		case http.StatusNotFound:
			err = provider.ErrInfoNotFound
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
			err = fmt.Errorf("javdb: request rejected by the api (HTTP %d)", r.StatusCode)
		default:
			err = fmt.Errorf("javdb: unexpected http status %d", r.StatusCode)
		}
	})

	if e := javdb.do(c, fmt.Sprintf(apiMoviePath, url.PathEscape(movieID)), nil); e != nil {
		if err != nil {
			return nil, err
		}
		return nil, e
	}
	return info, err
}

// NormalizeMovieKeyword impls MovieSearcher.NormalizeMovieKeyword.
//
// The engine treats an empty result as "this provider cannot handle the
// keyword". JavDB indexes censored, uncensored and FC2 titles alike, so
// nothing is declined here and the keyword is only trimmed. Its case is left
// alone: number searches are case-insensitive, and a title or actor search
// should not be rewritten on the way in.
func (javdb *JavDB) NormalizeMovieKeyword(keyword string) string {
	return strings.TrimSpace(keyword)
}

// SearchMovie impls MovieSearcher.SearchMovie.
func (javdb *JavDB) SearchMovie(keyword string) (results []*model.MovieSearchResult, err error) {
	c := javdb.ClonedCollector()

	c.OnResponse(func(r *colly.Response) {
		err = nil // a replayed request must not inherit the previous attempt's error
		var resp searchResponse
		if e := json.Unmarshal(r.Body, &resp); e != nil {
			err = fmt.Errorf("javdb: failed to parse the search response: %w", e)
			return
		}
		if !bool(resp.Success) && resp.Action != "" {
			err = resp.apiError()
			return
		}
		for _, m := range resp.Data.Movies {
			if m == nil || strings.TrimSpace(m.ID) == "" {
				continue
			}
			rewriteMovieImages(m)
			results = append(results, &model.MovieSearchResult{
				ID:          strings.TrimSpace(m.ID),
				Number:      strings.TrimSpace(m.Number),
				Title:       strings.TrimSpace(m.Title),
				Provider:    Name,
				Homepage:    fmt.Sprintf(moviePageURL, strings.TrimSpace(m.ID)),
				ThumbURL:    strings.TrimSpace(m.ThumbURL),
				CoverURL:    strings.TrimSpace(m.CoverURL),
				Score:       float64(m.Score),
				ReleaseDate: parser.ParseDate(m.ReleaseDate),
			})
		}
	})

	c.OnError(func(r *colly.Response, _ error) {
		if r == nil {
			return
		}
		switch r.StatusCode {
		case http.StatusNotFound:
			err = provider.ErrInfoNotFound
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
			err = fmt.Errorf("javdb: request rejected by the api (HTTP %d)", r.StatusCode)
		default:
			err = fmt.Errorf("javdb: unexpected http status %d", r.StatusCode)
		}
	})

	params := url.Values{}
	params.Set("q", keyword)
	params.Set("page", "1")
	if e := javdb.do(c, apiSearchPath, params); e != nil {
		if err != nil {
			return nil, err
		}
		return nil, e
	}
	return results, err
}

// resolveMovieID maps a printed number, e.g. "FC2-4925979", to the internal
// movie id that the detail endpoint expects.
//
// The search route is a keyword search, so its results can contain loosely
// related entries. A match is only accepted when it is unambiguous: an exact
// case-insensitive number match wins, otherwise a single result that is
// equivalent once separators and an FC2 prefix are ignored. A first hit is
// never picked, so an ambiguous keyword fails instead of returning the
// metadata of an unrelated movie.
func (javdb *JavDB) resolveMovieID(number string) (string, error) {
	results, err := javdb.SearchMovie(number)
	if err != nil {
		return "", err
	}

	var (
		movieID  string
		bestRank int
		conflict bool
	)
	for _, result := range results {
		if result == nil {
			continue
		}
		rank := matchRank(result.Number, number)
		switch {
		case rank == 0:
			continue
		case rank > bestRank:
			movieID, bestRank, conflict = result.ID, rank, false
		case rank == bestRank && result.ID != movieID:
			conflict = true
		}
	}
	if movieID == "" {
		return "", provider.ErrInfoNotFound
	}
	if conflict {
		return "", fmt.Errorf("javdb: ambiguous number %q matches several movies", number)
	}
	return movieID, nil
}

// matchRank scores how well a JavDB number matches the requested keyword.
// Higher is better, and 0 means "not a match". Ranks are ordered so that an
// exact match always beats a formatting-equivalent one.
func matchRank(number, want string) int {
	n := strings.ToUpper(strings.TrimSpace(number))
	w := strings.ToUpper(strings.TrimSpace(want))
	if n == "" || w == "" {
		return 0
	}
	switch {
	case n == w:
		return 3
	case compactNumber(n) == compactNumber(w):
		return 2
	default:
		return 0
	}
}

// compactNumber reduces a printed number to uppercase letters and digits and
// drops an FC2 prefix, so that a bare digits keyword ("4925979") matches the
// number JavDB prints for it ("FC2-4925979") and formatting-only differences
// such as separators are ignored.
func compactNumber(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	c := b.String()
	return strings.TrimPrefix(strings.TrimPrefix(c, "FC2PPV"), "FC2")
}

// buildMovieInfo maps a JavDB movie object to a *model.MovieInfo.
func buildMovieInfo(m *apiMovie) (*model.MovieInfo, error) {
	if m == nil {
		return nil, provider.ErrInfoNotFound
	}
	id := strings.TrimSpace(m.ID)
	if id == "" {
		return nil, provider.ErrInfoNotFound
	}

	// The API reports the runtime in minutes, which is the unit
	// model.MovieInfo.Runtime uses, and the date as "YYYY-MM-DD".
	info := &model.MovieInfo{
		ID:              id,
		Number:          strings.TrimSpace(m.Number),
		Provider:        Name,
		Homepage:        fmt.Sprintf(moviePageURL, id),
		Title:           strings.TrimSpace(m.Title),
		Summary:         strings.TrimSpace(m.Summary),
		ThumbURL:        strings.TrimSpace(m.ThumbURL),
		CoverURL:        strings.TrimSpace(m.CoverURL),
		Score:           float64(m.Score),
		Maker:           strings.TrimSpace(m.MakerName),
		Director:        strings.TrimSpace(m.DirectorName),
		Series:          strings.TrimSpace(m.SeriesName),
		Runtime:         int(m.Duration),
		ReleaseDate:     parser.ParseDate(m.ReleaseDate),
		PreviewVideoURL: strings.TrimSpace(m.PreviewVideoURL),
		PreviewImages:   []string{},
		Actors:          []string{},
		Genres:          []string{},
	}
	// MetaTube rejects metadata without a number or a title
	// (model.MovieInfo.IsValid), so fall back to the id and the original
	// title rather than dropping an otherwise complete entry.
	if info.Number == "" {
		info.Number = info.ID
	}
	if info.Title == "" {
		info.Title = strings.TrimSpace(m.OriginTitle)
	}

	for _, name := range m.Actors {
		if n := strings.TrimSpace(name); n != "" {
			info.Actors = append(info.Actors, n)
		}
	}
	for _, name := range m.Tags {
		if n := strings.TrimSpace(name); n != "" {
			info.Genres = append(info.Genres, n)
		}
	}
	for _, u := range m.PreviewImages {
		if s := strings.TrimSpace(u); s != "" {
			info.PreviewImages = append(info.PreviewImages, s)
		}
	}

	return info, nil
}

// fetchWebImagePrefix reads data.web_image_prefix from GET /api/v1/startup.
//
// The request is signed the same way as search and detail. This must not call
// rewriteImageURL or setWebImagePrefix: currentWebImagePrefix holds
// webImageMu across the call.
func (javdb *JavDB) fetchWebImagePrefix() (prefix string, err error) {
	c := javdb.ClonedCollector()

	c.OnResponse(func(r *colly.Response) {
		err = nil // a replayed request must not inherit the previous attempt's error
		var resp startupResponse
		if e := json.Unmarshal(r.Body, &resp); e != nil {
			err = fmt.Errorf("javdb: failed to parse the startup response: %w", e)
			return
		}
		if !bool(resp.Success) && resp.Action != "" {
			err = resp.apiError()
			return
		}
		prefix = strings.TrimSpace(resp.Data.WebImagePrefix)
		if prefix == "" {
			err = fmt.Errorf("javdb: startup response missing web_image_prefix")
		}
	})

	c.OnError(func(r *colly.Response, e error) {
		if r == nil || r.StatusCode == 0 {
			if e != nil {
				err = fmt.Errorf("javdb: startup request failed: %w", e)
			}
			return
		}
		err = fmt.Errorf("javdb: startup request failed (HTTP %d)", r.StatusCode)
	})

	if e := javdb.do(c, apiStartupPath, nil); e != nil {
		if err != nil {
			return "", err
		}
		return "", e
	}
	return prefix, err
}

// tokenEnv optionally carries a logged-in JavDB session JWT. Since
// December 2026 the app API rejects anonymous calls (UpgradeRequired /
// JWTVerificationError) no matter which app_version is sent, so a Bearer
// token copied from a normal browser login is the credential that restores
// access; the time-based signature is still sent alongside it.
const tokenEnv = "JAVDB_TOKEN"

// do performs a signed GET request against the JavDB app API.
//
// Every request carries the official Android app's identification (channel,
// version, platform, device) as query parameters and is signed with the
// process-wide device credentials (see device.go, signature.go). When
// JAVDB_TOKEN is set it is attached as a Bearer token; routes such as
// search require a logged-in account since December 2026.
func (javdb *JavDB) do(c *colly.Collector, endpoint string, params url.Values) error {
	q := appIdentity()
	for key, values := range params {
		for _, value := range values {
			q.Add(key, value)
		}
	}
	creds, err := getDeviceCredentials()
	if err != nil {
		return err
	}
	return javdb.doSigned(c, endpoint, q, creds, false)
}

// doSigned issues one request with the given device credentials. When the
// API answers with the DeviceExpired action the credentials are dropped, a
// fresh device is registered and the request is replayed once - mirroring
// the recovery in FlanChanXwO/javdb-cli (MIT).
func (javdb *JavDB) doSigned(c *colly.Collector, endpoint string, q url.Values, creds *deviceCredentials, retried bool) error {
	query := q.Encode()
	ts := time.Now().Unix()
	nonce, err := randomNonce()
	if err != nil {
		return fmt.Errorf("javdb: generate request nonce: %w", err)
	}

	// Watch this attempt for DeviceExpired. Handlers run in registration
	// order, so the caller's parser (registered first) still observes the
	// response; after a replay its error is overwritten by the fresh
	// response because each OnResponse starts by clearing err.
	expired := new(bool)
	c.OnResponse(func(r *colly.Response) {
		var env apiEnvelope
		if json.Unmarshal(r.Body, &env) == nil && env.Action == "DeviceExpired" {
			*expired = true
		}
	})

	headers := http.Header{}
	headers.Set(headerTS, strconv.FormatInt(ts, 10))
	headers.Set(headerNonce, nonce)
	headers.Set(headerSign, signRequest(creds.DeviceID, creds.DeviceSecret,
		http.MethodGet, endpoint, query, nil, ts, nonce))
	headers.Set(headerDevice, creds.DeviceID)
	headers.Set("accept", "application/json")
	headers.Set("accept-language", appAcceptLanguage)
	// The header map replaces the collector's, so the Dart UA must be set
	// explicitly; otherwise colly would fill in a randomised browser agent
	// that the API has never been shown to accept.
	headers.Set("user-agent", appUserAgent)
	if token := strings.TrimSpace(os.Getenv(tokenEnv)); token != "" {
		headers.Set("Authorization", "Bearer "+token)
	}

	requestURL := apiHost + endpoint + "?" + query
	if err := c.Request(http.MethodGet, requestURL, nil, nil, headers); err != nil {
		return err
	}
	if *expired && !retried {
		invalidateDevice()
		fresh, err := getDeviceCredentials()
		if err != nil {
			return err
		}
		return javdb.doSigned(c, endpoint, q, fresh, true)
	}
	return nil
}

func init() {
	provider.Register(Name, New)
}
