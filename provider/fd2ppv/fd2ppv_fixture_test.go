package fd2ppv

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/language"

	"github.com/metatube-community/metatube-sdk-go/provider/internal/scraper"
)

// hostRewriter sends every request to the test server while keeping the
// original fd2ppv.cc URL on the request colly sees.
type hostRewriter struct{ target *url.URL }

func (h hostRewriter) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Scheme = h.target.Scheme
	r.URL.Host = h.target.Host
	r.Host = h.target.Host
	resp, err := http.DefaultTransport.RoundTrip(r)
	if resp != nil {
		// Report the original URL so colly resolves links against fd2ppv.cc.
		resp.Request = req
	}
	return resp, err
}

// routingHandler serves the captured pages by path, emulating the site's
// exact-ID auto-redirect (302 to the article page).
func routingHandler(t *testing.T) http.HandlerFunc {
	t.Helper()
	article := serveFile(t, "testdata/article.html")
	search := serveFile(t, "testdata/search.html")
	listing := serveFile(t, "testdata/listing.html")
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/articles/7777777"):
			// A Cloudflare interstitial served with HTTP 200.
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!DOCTYPE html><html lang="en-US"><head><title>Just a moment...</title></head><body><div id="cf-chl-widget-x"></div></body></html>`))
		case strings.HasPrefix(r.URL.Path, "/articles/"):
			article(w, r)
		case r.URL.Query().Get("keyword") == "challenge":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!DOCTYPE html><html lang="en-US"><head><title>Just a moment...</title></head><body><div id="cf-chl-widget-x"></div></body></html>`))
		case r.URL.Query().Get("keyword") == "5026496":
			search(w, r)
		case r.URL.Query().Get("keyword") == "heyzo-1234",
			r.URL.Query().Get("keyword") == "redirect-me":
			// The site's ID detector redirects exact matches.
			http.Redirect(w, r, "/articles/5026496", http.StatusFound)
		case r.URL.Query().Get("keyword") == "empty":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<html><body><p>no results</p></body></html>`))
		default:
			listing(w, r)
		}
	}
}

func newFixtureProvider(t *testing.T, handler http.HandlerFunc) *FD2PPV {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	target, _ := url.Parse(srv.URL)
	return &FD2PPV{scraper.NewDefaultScraper(Name, baseURL, Priority, language.Japanese,
		scraper.WithTransport(hostRewriter{target}))}
}

func serveFile(t *testing.T, name string) http.HandlerFunc {
	t.Helper()
	body, err := os.ReadFile(name)
	require.NoError(t, err)
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(body)
	}
}

func TestFD2PPV_GetMovieInfo(t *testing.T) {
	p := newFixtureProvider(t, routingHandler(t))

	for _, id := range []string{"5026496", "FC2-5026496", "FC2-PPV-5026496"} {
		info, err := p.GetMovieInfoByID(id)
		if assert.NoError(t, err, id) {
			assert.Equal(t, "5026496", info.ID, id)
			assert.Equal(t, "FC2-5026496", info.Number, id)
			assert.Equal(t, "fd2ppv", info.Provider, id)
			assert.Contains(t, info.Title, "初めてのデカマラ", id)
			assert.Equal(t, "2026-12-20", time.Time(info.ReleaseDate).Format("2006-01-02"), id)
			assert.Equal(t, 22, info.Runtime, id)
			assert.Equal(t, "iShowSpeed生ハメ", info.Maker, id)
			assert.Contains(t, strings.Join(info.Genres, "|"), "中出", id)
			assert.Contains(t, info.CoverURL, "contents.fc2.com", id)
			assert.Contains(t, info.ThumbURL, "xximgs.cc", id)
			assert.Len(t, info.PreviewImages, 11, id)
			assert.Equal(t, "https://fd2ppv.cc/articles/5026496", info.Homepage, id)
			assert.NotContains(t, info.Actors, "不明", id)
			assert.True(t, info.IsValid(), id)
		}
	}

	info, err := p.GetMovieInfoByURL("https://fd2ppv.cc/articles/5026496")
	if assert.NoError(t, err) {
		assert.Equal(t, "5026496", info.ID)
		assert.Equal(t, "FC2-5026496", info.Number)
	}

	// Non-FC2 IDs resolve through the search page (302 by the ID detector).
	info, err = p.GetMovieInfoByID("heyzo-1234")
	if assert.NoError(t, err) {
		assert.Equal(t, "5026496", info.ID)
		assert.Equal(t, "FC2-5026496", info.Number)
	}

	_, err = p.GetMovieInfoByID("")
	assert.Error(t, err)

	_, err = p.GetMovieInfoByURL("https://fd2ppv.cc/")
	assert.Error(t, err)
}

func TestFD2PPV_SearchMovie(t *testing.T) {
	p := newFixtureProvider(t, routingHandler(t))

	// Single-card search result page.
	results, err := p.SearchMovie("5026496")
	if assert.NoError(t, err) {
		assert.Len(t, results, 1)
		result := results[0]
		assert.Equal(t, "5026496", result.ID)
		assert.Equal(t, "FC2-5026496", result.Number)
		assert.Equal(t, "fd2ppv", result.Provider)
		assert.Contains(t, result.Title, "初めてのデカマラ")
		assert.Contains(t, result.CoverURL, "contents.fc2.com")
		assert.True(t, result.IsValid())
	}

	// Multi-result listing page.
	results, err = p.SearchMovie("some title")
	if assert.NoError(t, err) {
		assert.GreaterOrEqual(t, len(results), 3)
		for _, result := range results {
			assert.Equal(t, "fd2ppv", result.Provider)
			assert.NotEmpty(t, result.ID)
			assert.NotEmpty(t, result.Number)
			assert.NotEmpty(t, result.Title)
			assert.NotEmpty(t, result.Homepage)
			assert.True(t, result.IsValid())
		}
	}

	// Exact-ID redirect: search → 302 → article page.
	results, err = p.SearchMovie("redirect-me")
	if assert.NoError(t, err) {
		assert.Len(t, results, 1)
		assert.Equal(t, "5026496", results[0].ID)
		assert.Equal(t, "FC2-5026496", results[0].Number)
	}

	_, err = p.SearchMovie("")
	assert.Error(t, err)

	// No results at all.
	_, err = p.SearchMovie("empty")
	assert.Error(t, err)
}

func TestFD2PPV_CloudflareChallenge(t *testing.T) {
	p := newFixtureProvider(t, routingHandler(t))

	// Direct article fetch that hits the interstitial must report the
	// challenge, not a misleading "info not found".
	_, err := p.GetMovieInfoByID("7777777")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cloudflare")

	// Same for the search path.
	_, err = p.SearchMovie("challenge")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cloudflare")
}

func TestFD2PPV_ParseMovieIDFromURL(t *testing.T) {
	p := New()
	id, err := p.ParseMovieIDFromURL("https://fd2ppv.cc/articles/5026496")
	assert.NoError(t, err)
	assert.Equal(t, "5026496", id)

	_, err = p.ParseMovieIDFromURL("https://fd2ppv.cc/actresses/xxx")
	assert.Error(t, err)
}

func TestFD2PPV_NormalizeMovieKeyword(t *testing.T) {
	p := New()
	assert.Equal(t, "5026496", p.NormalizeMovieKeyword("  5026496 "))
	assert.Equal(t, "", p.NormalizeMovieKeyword("   "))
}

func TestFD2PPV_CardNumber(t *testing.T) {
	assert.Equal(t, "FC2-5026496", cardNumber("5026496", "5026496"))
	assert.Equal(t, "FC2-5026496", cardNumber("FC2-PPV-5026496", "5026496"))
	assert.Equal(t, "HEYZO-1234", cardNumber("heyzo-1234", "1234567"))
	assert.Equal(t, "FC2-9999999", cardNumber("", "9999999"))
}
