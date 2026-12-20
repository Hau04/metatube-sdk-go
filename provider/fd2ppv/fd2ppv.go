package fd2ppv

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/gocolly/colly/v2"
	"golang.org/x/text/language"

	"github.com/metatube-community/metatube-sdk-go/common/parser"
	mterrors "github.com/metatube-community/metatube-sdk-go/errors"
	"github.com/metatube-community/metatube-sdk-go/model"
	"github.com/metatube-community/metatube-sdk-go/provider"
	"github.com/metatube-community/metatube-sdk-go/provider/fc2/fc2util"
	"github.com/metatube-community/metatube-sdk-go/provider/internal/scraper"
)

var (
	_ provider.MovieProvider = (*FD2PPV)(nil)
	_ provider.MovieSearcher = (*FD2PPV)(nil)
)

const (
	Name     = "fd2ppv"
	Priority = 1000 - 3
)

const (
	baseURL   = "https://fd2ppv.cc/"
	movieURL  = "https://fd2ppv.cc/articles/%s"
	searchURL = "https://fd2ppv.cc/?keyword=%s"
)

// fd2ppv.cc sits behind Cloudflare. Requests that look like a real
// browser navigate get through far more often than colly's randomised
// default UA, so the full header set is pinned.
const browserUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

var browserHeaders = map[string]string{
	"Accept":                    "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8",
	"Accept-Language":           "ja,en;q=0.9",
	"Sec-Fetch-Dest":            "document",
	"Sec-Fetch-Mode":            "navigate",
	"Sec-Fetch-Site":            "none",
	"Sec-Fetch-User":            "?1",
	"Upgrade-Insecure-Requests": "1",
}

// errChallenge reports a Cloudflare interstitial instead of the real page,
// so logs say "challenge" rather than a misleading "info not found".
var errChallenge = mterrors.New(http.StatusServiceUnavailable,
	"fd2ppv: blocked by cloudflare challenge")

var challengePattern = regexp.MustCompile(`(?i)just a moment|checking your browser|cf-chl-widget|cf_chl_opt`)

var (
	articlePathPattern  = regexp.MustCompile(`^/articles/(\d+)/?$`)
	fc2ArticlePattern   = regexp.MustCompile(`contents\.fc2\.com/article/(\d+)`)
	datePattern         = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	durationPattern     = regexp.MustCompile(`^\d{1,3}:\d{2}:\d{2}$`)
	fc2NumberPattern    = regexp.MustCompile(`(?i)^(?:FC2(?:[-_\s]?PPV)?[-_\s]?)(\d+)$`)
	digitPattern        = regexp.MustCompile(`^\d+$`)
	letterPrefixPattern = regexp.MustCompile(`(?i)^([A-Za-z][A-Za-z0-9]*)-`)
	digitsPattern       = regexp.MustCompile(`\d+`)
)

// FD2PPV scrapes fd2ppv.cc (FD2 wiki), a metadata index covering FC2 and
// other amateur studios. It is especially useful for older works whose
// primary sources no longer return results.
type FD2PPV struct {
	*scraper.Scraper
}

func New() *FD2PPV {
	return &FD2PPV{scraper.NewDefaultScraper(Name, baseURL, Priority, language.Japanese,
		scraper.WithUserAgent(browserUserAgent),
		scraper.WithHeaders(browserHeaders))}
}

// watchChallenge flags responses that are a Cloudflare interstitial
// rather than the real page. The returned pointer is set once any
// response looks like a challenge.
func watchChallenge(c *colly.Collector) *bool {
	blocked := new(bool)
	c.OnResponse(func(r *colly.Response) {
		switch r.StatusCode {
		case http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable:
			*blocked = true
		default:
			if r.StatusCode == http.StatusOK && challengePattern.Match(r.Body) {
				*blocked = true
			}
		}
	})
	return blocked
}

func (f *FD2PPV) ParseMovieIDFromURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", provider.ErrInvalidURL
	}
	if ss := articlePathPattern.FindStringSubmatch(u.Path); len(ss) == 2 {
		return ss[1], nil
	}
	return "", provider.ErrInvalidURL
}

func (f *FD2PPV) GetMovieInfoByID(id string) (*model.MovieInfo, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, provider.ErrInvalidID
	}
	// FC2 numbers (bare digits or FC2/FC2-PPV prefixed) map directly to
	// the article path; every other format goes through the search page,
	// whose ID detector resolves it to the right article.
	if num := fc2util.ParseNumber(id); num != "" {
		return f.GetMovieInfoByURL(fmt.Sprintf(movieURL, num))
	}
	return f.searchInfo(id)
}

func (f *FD2PPV) GetMovieInfoByURL(rawURL string) (*model.MovieInfo, error) {
	id, err := f.ParseMovieIDFromURL(rawURL)
	if err != nil {
		return nil, err
	}
	info := &model.MovieInfo{
		ID:            id,
		Provider:      f.Name(),
		Homepage:      fmt.Sprintf(movieURL, id),
		Actors:        []string{},
		Genres:        []string{},
		PreviewImages: []string{},
	}
	c, blocked := f.newArticleCollector(info)
	if err := c.Visit(info.Homepage); err != nil {
		return nil, err
	}
	if *blocked {
		return nil, errChallenge
	}
	if info.Title == "" {
		// Not found or an unrecognised page.
		return nil, provider.ErrInfoNotFound
	}
	return info, nil
}

// searchInfo resolves an arbitrary work ID (heyzo-1234, 160101_001, ...)
// through the site's search/ID-detector and returns the full info.
func (f *FD2PPV) searchInfo(keyword string) (*model.MovieInfo, error) {
	info := &model.MovieInfo{
		Provider:      f.Name(),
		Actors:        []string{},
		Genres:        []string{},
		PreviewImages: []string{},
	}
	var redirectedID string
	c := f.ClonedCollector()
	c.ParseHTTPErrorResponse = true
	blocked := watchChallenge(c)
	f.bindArticle(c, info, &redirectedID)
	c.OnHTML(`h1.work-title`, func(e *colly.HTMLElement) {
		// Exact-match searches redirect straight to the article page;
		// the article handler above already parsed its content.
		if redirectedID == "" {
			redirectedID = digitsPattern.FindString(e.Text)
		}
	})
	if err := c.Visit(fmt.Sprintf(searchURL, url.QueryEscape(keyword))); err != nil {
		return nil, err
	}
	if *blocked {
		return nil, errChallenge
	}
	if info.Title != "" && info.ID != "" {
		info.Homepage = fmt.Sprintf(movieURL, info.ID)
		return info, nil
	}
	if redirectedID != "" {
		return f.GetMovieInfoByURL(fmt.Sprintf(movieURL, redirectedID))
	}
	return nil, provider.ErrInfoNotFound
}

func (f *FD2PPV) NormalizeMovieKeyword(keyword string) string {
	return strings.TrimSpace(keyword)
}

func (f *FD2PPV) SearchMovie(keyword string) ([]*model.MovieSearchResult, error) {
	keyword = f.NormalizeMovieKeyword(keyword)
	if keyword == "" {
		return nil, provider.ErrInvalidKeyword
	}
	var (
		results      []*model.MovieSearchResult
		redirectedID string
	)
	c := f.ClonedCollector()
	c.ParseHTTPErrorResponse = true
	blocked := watchChallenge(c)
	c.OnHTML(`div.artist-card`, func(e *colly.HTMLElement) {
		if result := f.parseSearchCard(e); result != nil {
			results = append(results, result)
		}
	})
	c.OnHTML(`h1.work-title`, func(e *colly.HTMLElement) {
		if redirectedID == "" {
			redirectedID = digitsPattern.FindString(e.Text)
		}
	})
	if err := c.Visit(fmt.Sprintf(searchURL, url.QueryEscape(keyword))); err != nil {
		return nil, err
	}
	if *blocked {
		return nil, errChallenge
	}
	if len(results) == 0 && redirectedID != "" {
		info, err := f.GetMovieInfoByURL(fmt.Sprintf(movieURL, redirectedID))
		if err != nil {
			return nil, err
		}
		return []*model.MovieSearchResult{info.ToSearchResult()}, nil
	}
	if len(results) == 0 {
		return nil, provider.ErrInfoNotFound
	}
	return results, nil
}

// parseSearchCard converts one result card into a MovieSearchResult. The
// card's heading carries the native work ID (bare digits for FC2), while
// the link always points at the numeric article path.
func (f *FD2PPV) parseSearchCard(e *colly.HTMLElement) *model.MovieSearchResult {
	href, ok := e.DOM.Find(`h3 a`).Attr("href")
	if !ok {
		href, ok = e.DOM.Find(`a[href^="/articles/"]`).Attr("href")
	}
	if !ok {
		return nil
	}
	id, err := f.ParseMovieIDFromURL(e.Request.AbsoluteURL(href))
	if err != nil {
		return nil
	}
	native := strings.TrimSpace(e.DOM.Find(`h3 a`).Text())
	title := strings.TrimSpace(e.DOM.Find(`div.artist-content`).Text())
	if title == "" {
		return nil
	}
	releaseDate := parser.ParseDate(strings.TrimSpace(e.DOM.Find(`div.artist-release span`).Text()))
	var photos []string
	for _, u := range strings.Fields(e.DOM.Find(`div.work-photos`).Text()) {
		photos = append(photos, e.Request.AbsoluteURL(u))
	}
	coverURL, thumbURL := "", ""
	if len(photos) > 0 {
		coverURL = photos[len(photos)-1]
		thumbURL = photos[0]
	}
	return &model.MovieSearchResult{
		ID:          id,
		Number:      cardNumber(native, id),
		Title:       title,
		Provider:    f.Name(),
		Homepage:    fmt.Sprintf(movieURL, id),
		ThumbURL:    thumbURL,
		CoverURL:    coverURL,
		ReleaseDate: releaseDate,
	}
}

// cardNumber derives the provider-facing movie number from the native work
// ID shown on the card: bare digits are FC2 works, prefix-style IDs keep
// their publisher prefix (uppercased to match the other providers).
func cardNumber(native, articleID string) string {
	native = strings.TrimSpace(native)
	switch {
	case native == "":
		return "FC2-" + articleID
	case digitPattern.MatchString(native):
		return "FC2-" + native
	case fc2NumberPattern.MatchString(native):
		return "FC2-" + fc2util.ParseNumber(native)
	case letterPrefixPattern.MatchString(native):
		ss := letterPrefixPattern.FindStringSubmatch(native)
		return strings.ToUpper(ss[1]) + native[len(ss[1]):]
	default:
		return native
	}
}

// newArticleCollector binds the article-page parsers, writing into info,
// and returns a flag that reports whether a Cloudflare challenge was hit.
func (f *FD2PPV) newArticleCollector(info *model.MovieInfo) (*colly.Collector, *bool) {
	c := f.ClonedCollector()
	c.ParseHTTPErrorResponse = true
	blocked := watchChallenge(c)
	f.bindArticle(c, info, nil)
	return c, blocked
}

func (f *FD2PPV) bindArticle(c *colly.Collector, info *model.MovieInfo, redirectedID *string) {
	// Language-independent structured data.
	c.OnHTML(`script[type="application/ld+json"]`, func(e *colly.HTMLElement) {
		data := struct {
			Type          string `json:"@type"`
			Name          string `json:"name"`
			Description   string `json:"description"`
			DatePublished string `json:"datePublished"`
		}{}
		if json.Unmarshal([]byte(strings.TrimSpace(e.Text)), &data) != nil {
			return
		}
		if data.Type != "" && data.Type != "Movie" {
			return
		}
		if num := normalizeNumber(data.Name); num != "" && info.Number == "" {
			info.Number = num
		}
		if info.Title == "" && strings.TrimSpace(data.Description) != "" {
			info.Title = strings.TrimSpace(data.Description)
		}
		if time.Time(info.ReleaseDate).IsZero() && strings.TrimSpace(data.DatePublished) != "" {
			info.ReleaseDate = parser.ParseDate(data.DatePublished)
		}
	})

	// Full title (server-rendered, works in every UI language).
	c.OnHTML(`div.work-brief`, func(e *colly.HTMLElement) {
		if title := strings.TrimSpace(e.Text); title != "" {
			info.Title = title
		}
	})

	// Fallbacks keyed off the article heading.
	c.OnHTML(`h1.work-title`, func(e *colly.HTMLElement) {
		if redirectedID != nil && *redirectedID == "" {
			*redirectedID = digitsPattern.FindString(e.Text)
			if *redirectedID != "" {
				info.ID = *redirectedID
			}
		}
		if info.Number == "" {
			if digits := digitsPattern.FindString(e.Text); digits != "" {
				info.Number = "FC2-" + digits
			}
		}
	})

	// Meta field pairs: the value's shape identifies it, so no label
	// translation is needed (ja/zh/en UIs all parse the same way).
	c.OnHTML(`div.work-meta`, func(e *colly.HTMLElement) {
		e.DOM.Find(`div.work-meta-label`).Each(func(_ int, s *goquery.Selection) {
			value := s.Next()
			if value.Length() == 0 {
				return
			}
			text := strings.TrimSpace(value.Text())
			switch id, _ := value.Attr("id"); {
			case id == "duration" || durationPattern.MatchString(text):
				if info.Runtime == 0 {
					info.Runtime = parser.ParseRuntime(text)
				}
			case datePattern.MatchString(text):
				if time.Time(info.ReleaseDate).IsZero() {
					info.ReleaseDate = parser.ParseDate(text)
				}
			case value.Find(`a[href^="/channels/"]`).Length() > 0:
				// Seller/channel doubles as the maker.
				if info.Maker == "" {
					info.Maker = text
				}
			}
		})
	})

	// FC2 canonical link, used to confirm bare-digit numbers.
	var externalID string
	c.OnHTML(`a[href*="contents.fc2.com/article/"]`, func(e *colly.HTMLElement) {
		if externalID == "" {
			if ss := fc2ArticlePattern.FindStringSubmatch(e.Request.AbsoluteURL(e.Attr("href"))); len(ss) == 2 {
				externalID = ss[1]
			}
		}
	})

	// Genres.
	c.OnHTML(`div.work-tags a`, func(e *colly.HTMLElement) {
		if genre := strings.TrimSpace(e.Text); genre != "" {
			info.Genres = append(info.Genres, genre)
		}
	})

	// Artists (unknown placeholders like 不明 are skipped).
	c.OnHTML(`div.artist-info-card h3.artist-name`, func(e *colly.HTMLElement) {
		addActor(info, strings.TrimSpace(e.DOM.Find(`span`).First().Text()))
	})
	c.OnHTML(`a[href^="/actresses/"]`, func(e *colly.HTMLElement) {
		addActor(info, strings.TrimSpace(e.Text))
	})

	// Preview photos: the hidden list is space-separated; the image
	// section is a fallback when the list is missing.
	c.OnHTML(`div.work-original-photos`, func(e *colly.HTMLElement) {
		for _, u := range strings.Fields(e.Text) {
			info.PreviewImages = appendUnique(info.PreviewImages, e.Request.AbsoluteURL(u))
		}
	})
	c.OnHTML(`div.work-image-section img`, func(e *colly.HTMLElement) {
		if src := strings.TrimSpace(e.Attr("src")); src != "" {
			info.PreviewImages = appendUnique(info.PreviewImages, e.Request.AbsoluteURL(src))
		}
	})

	c.OnScraped(func(_ *colly.Response) {
		// Last photo is the cover (matches the site's own cards),
		// first one becomes the thumbnail.
		if len(info.PreviewImages) > 0 {
			info.CoverURL = info.PreviewImages[len(info.PreviewImages)-1]
			info.ThumbURL = info.PreviewImages[0]
			info.PreviewImages = info.PreviewImages[:len(info.PreviewImages)-1]
		}
		// Bare-digit numbers are FC2 only when the canonical FC2 link
		// agrees; otherwise trust the page as-is.
		if externalID != "" && (info.Number == "" || digitPattern.MatchString(info.Number)) {
			info.Number = "FC2-" + externalID
		}
	})
}

// normalizeNumber maps the JSON-LD name (e.g. "FC2-PPV-5026496") onto the
// number format used by the other FC2 providers ("FC2-5026496").
func normalizeNumber(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if ss := fc2NumberPattern.FindStringSubmatch(name); len(ss) == 2 {
		return "FC2-" + ss[1]
	}
	return name
}

func addActor(info *model.MovieInfo, name string) {
	if name == "" || isUnknownName(name) {
		return
	}
	info.Actors = appendUnique(info.Actors, name)
}

func isUnknownName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "不明", "未知", "不詳", "unknown", "n/a", "なし", "无", "無", "none", "-":
		return true
	}
	return false
}

func appendUnique(list []string, v string) []string {
	for _, item := range list {
		if item == v {
			return list
		}
	}
	return append(list, v)
}

func init() {
	provider.Register(Name, New)
}
