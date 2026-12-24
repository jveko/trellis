package research

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jveko/trellis/internal/cursor"
	"github.com/jveko/trellis/internal/provider"
)

// researchBasis is the canonical identity of a fresh research request. Two
// requests with the same basis may share a cached full response for cursor
// continuation.
type researchBasis struct {
	Query          string
	Mode           string
	Intent         string
	Strategy       string
	IncludeDomains []string
	ExcludeDomains []string
	FromDate       string
	ToDate         string
	WebMax         int
	ScrapeTopN     int
}

func (b researchBasis) cacheKey() string {
	raw, err := json.Marshal(b)
	if err != nil {
		// Every field is a JSON-safe primitive or string slice, so this is
		// defensive only.
		raw = []byte(fmt.Sprintf("%#v", b))
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func (b researchBasis) snapshotCacheKey() (string, error) {
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("generate page cache key: %w", err)
	}
	return b.cacheKey() + "-" + hex.EncodeToString(nonce[:]), nil
}

// paginate stores the full response when scraped pages exceed one page and
// returns the first page with a short opaque continuation cursor.
func (a *Aggregator) paginate(full *Response, basis researchBasis, pageSize int) (*Response, error) {
	if len(full.ScrapedPages) <= pageSize {
		return full, nil
	}
	cacheKey, err := basis.snapshotCacheKey()
	if err != nil {
		return nil, err
	}
	a.pageCache.Set(cacheKey, cloneResponse(full), pageCacheTTL)
	token, err := a.signer.Encode(cursor.Payload{
		Query:    basis.Query,
		Page:     2,
		PageSize: pageSize,
		CacheKey: cacheKey,
	})
	if err != nil {
		return nil, fmt.Errorf("create research cursor: %w", err)
	}
	page1 := *full
	page1.ScrapedPages = cloneScrapedPages(full.ScrapedPages[:pageSize])
	page1.Pagination = &Pagination{
		Page:     1,
		PageSize: pageSize,
		HasMore:  true,
		Total:    len(full.ScrapedPages),
		Cursor:   token,
	}
	return &page1, nil
}

// continueResearch serves a paginated follow-up from the cached full response
// without re-running search, extraction, or synthesis.
func (a *Aggregator) continueResearch(req Request) (*Response, error) {
	payload, err := a.signer.Decode(req.Cursor)
	if err != nil {
		if errors.Is(err, cursor.ErrExpired) {
			return nil, ErrCursorExpired
		}
		return nil, ErrInvalidCursor
	}
	if query := strings.TrimSpace(req.Query); query != "" && query != payload.Query {
		return nil, &InvalidContinuationError{
			Param:    "query",
			Message:  "cursor does not match query",
			HintText: continuationHint,
		}
	}
	full, ok := a.pageCache.Get(payload.CacheKey)
	if !ok || full == nil {
		return nil, ErrCursorExpired
	}
	pageSize := payload.PageSize
	if pageSize < minPageSize {
		return nil, ErrInvalidCursor
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}
	page := payload.Page
	start, end, hasMore := pageBounds(len(full.ScrapedPages), page, pageSize)
	var pageSlice []ScrapedPage
	if start < len(full.ScrapedPages) {
		pageSlice = cloneScrapedPages(full.ScrapedPages[start:end])
	} else {
		pageSlice = []ScrapedPage{}
	}
	var nextCursor string
	if hasMore {
		nextCursor, err = a.signer.Encode(cursor.Payload{
			Query:    payload.Query,
			Page:     page + 1,
			PageSize: pageSize,
			CacheKey: payload.CacheKey,
			IssuedAt: payload.IssuedAt,
		})
		if err != nil {
			return nil, fmt.Errorf("create research cursor: %w", err)
		}
	}
	var evidence *Evidence
	if full.Evidence != nil {
		evidence = &Evidence{
			Summary:            full.Evidence.Summary,
			ProvidersConsulted: cloneSlice(full.Evidence.ProvidersConsulted),
			Partial:            full.Evidence.Partial,
		}
	}
	reportProgress(req, progressStepComplete, progressMessageComplete)
	return &Response{
		Query:          full.Query,
		WebResults:     []provider.SearchResult{},
		ScrapedPages:   pageSlice,
		Citations:      cloneSlice(full.Citations),
		ProviderErrors: cloneSlice(full.ProviderErrors),
		Evidence:       evidence,
		Pagination: &Pagination{
			Page:     page,
			PageSize: pageSize,
			HasMore:  hasMore,
			Total:    len(full.ScrapedPages),
			Cursor:   nextCursor,
		},
	}, nil
}

func pageBounds(total, page, pageSize int) (start, end int, hasMore bool) {
	if total <= 0 || page < 1 || pageSize < 1 {
		return 0, 0, false
	}
	if page-1 > total/pageSize {
		return total, total, false
	}
	start = (page - 1) * pageSize
	if start > total {
		start = total
	}
	end = start + pageSize
	if end > total {
		end = total
	}
	return start, end, end < total
}

func cloneResponse(src *Response) *Response {
	if src == nil {
		return nil
	}
	dst := *src
	dst.WebResults = cloneSlice(src.WebResults)
	dst.ScrapedPages = cloneScrapedPages(src.ScrapedPages)
	dst.Citations = cloneSlice(src.Citations)
	dst.ProviderErrors = cloneSlice(src.ProviderErrors)
	if src.Evidence != nil {
		evidence := *src.Evidence
		evidence.ProvidersConsulted = cloneSlice(src.Evidence.ProvidersConsulted)
		dst.Evidence = &evidence
	}
	if src.Pagination != nil {
		pagination := *src.Pagination
		dst.Pagination = &pagination
	}
	return &dst
}

func cloneScrapedPages(src []ScrapedPage) []ScrapedPage {
	if src == nil {
		return nil
	}
	dst := make([]ScrapedPage, len(src))
	copy(dst, src)
	for i := range dst {
		dst[i].Warnings = cloneSlice(src[i].Warnings)
	}
	return dst
}

func cloneSlice[T any](src []T) []T {
	if src == nil {
		return nil
	}
	dst := make([]T, len(src))
	copy(dst, src)
	return dst
}
