package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
)

const gfriendsTreeURL = "https://cdn.jsdelivr.net/gh/gfriends/gfriends@master/Filetree.json"
const defaultJavDBBaseURL = "https://javdb570.com"

type ProviderService struct {
	upstream        *Upstream
	cacheDir        string
	refresh         bool
	indexMu         sync.Mutex
	indexReady      bool
	indexDB         *sql.DB
	nameAliases     map[string][]string
	lookupCache     sync.Map
	revisionCache   sync.Map
	indexChecked    time.Time
	indexSourceMod  time.Time
	indexSourceSize int64
	indexRefreshErr error
}

type providerScrapeError struct{ errors []error }

func (err *providerScrapeError) Error() string {
	parts := make([]string, 0, len(err.errors))
	for _, item := range err.errors {
		parts = append(parts, item.Error())
	}
	return strings.Join(parts, "; ")
}

func (err *providerScrapeError) Unwrap() []error { return err.errors }

func (err *providerScrapeError) Retryable() bool {
	for _, item := range err.errors {
		if isRetryableUpstreamError(item) {
			return true
		}
	}
	return false
}

func NewProviderService(upstream *Upstream, cacheDir string, refresh bool) *ProviderService {
	return &ProviderService{upstream: upstream, cacheDir: cacheDir, refresh: refresh}
}

func (service *ProviderService) Close() error {
	service.indexMu.Lock()
	defer service.indexMu.Unlock()
	if service.indexDB == nil {
		return nil
	}
	err := service.indexDB.Close()
	service.indexDB = nil
	service.indexReady = false
	service.indexChecked = time.Time{}
	service.indexRefreshErr = nil
	return err
}

// scrapeNeeds 描述本次真正缺少、需要向来源查询的字段。
// 只查缺失字段可以避免为已有简介去请求图片来源，或为已有头像去请求简介来源。
type scrapeNeeds struct {
	image     bool
	biography bool
}

var fullScrapeNeeds = scrapeNeeds{image: true, biography: true}

func (service *ProviderService) Scrape(ctx context.Context, name string) (*ActorProfile, error) {
	return service.ScrapeWithAliases(ctx, name)
}

func (service *ProviderService) ScrapeWithAliases(ctx context.Context, name string, additionalNames ...string) (*ActorProfile, error) {
	return service.ScrapeWithAliasesNeeded(ctx, name, fullScrapeNeeds, additionalNames...)
}

func (service *ProviderService) ScrapeWithAliasesNeeded(ctx context.Context, name string, needs scrapeNeeds, additionalNames ...string) (*ActorProfile, error) {
	lookupNames := service.lookupNames(name, additionalNames...)
	profiles := make([]*ActorProfile, 0, len(lookupNames))
	var failures []error
	for index, lookupName := range lookupNames {
		if index > 0 {
			fmt.Printf("%s 未找到完整资料，尝试备用名称：%s\n", name, lookupName)
		}
		profile, err := service.scrapeOneName(ctx, lookupName, needs)
		if profile != nil {
			profile.Name = name
			profiles = append(profiles, profile)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("名称 %s：%w", lookupName, err))
		}
		if isBatchPauseError(err) {
			break
		}
		merged := mergeActorProfiles(name, profiles...)
		if profileSatisfiesNeeds(merged, needs) {
			break
		}
	}
	merged := mergeActorProfiles(name, profiles...)
	if len(failures) > 0 {
		return merged, &providerScrapeError{errors: failures}
	}
	return merged, nil
}

func (service *ProviderService) fetchFallbackPortrait(ctx context.Context, name string, aliases []string, previous *ActorProfile, cache string, refresh bool) ([]byte, string, error) {
	seen := make(map[string]bool)
	for _, candidate := range portraitCandidates(previous) {
		seen[candidate.URL] = true
	}
	var retryErr error
	for _, lookupName := range service.lookupNames(name, aliases...) {
		for _, source := range []struct {
			name string
			run  func(context.Context, *Upstream, string) (*ActorProfile, error)
		}{{"JavDB", scrapeJavDB}, {"Wikidata", scrapeWikidata}} {
			profile, err := source.run(ctx, service.upstream, lookupName)
			if err != nil {
				fmt.Printf("%s 的来源 %s 查询失败：%v\n", name, source.name, err)
				if isBatchPauseError(err) {
					return nil, "", err
				}
				if retryErr == nil && isRetryableUpstreamError(err) {
					retryErr = err
				}
			}
			for _, candidate := range portraitCandidates(profile) {
				if seen[candidate.URL] {
					continue
				}
				seen[candidate.URL] = true
				image, err := fetchPortrait(ctx, service.upstream, candidate.URL, cache, refresh)
				if err == nil {
					return image, source.name, nil
				}
				fmt.Printf("  来源 %s 的头像处理失败：%v\n", source.name, err)
				if isBatchPauseError(err) {
					return nil, "", err
				}
				if retryErr == nil && isRetryableUpstreamError(err) {
					retryErr = err
				}
			}
		}
	}
	return nil, "", retryErr
}

func profileSatisfiesNeeds(profile *ActorProfile, needs scrapeNeeds) bool {
	if profile == nil {
		return false
	}
	if needs.image && len(portraitCandidates(profile)) == 0 {
		return false
	}
	if needs.biography && strings.TrimSpace(profile.Biography) == "" {
		return false
	}
	return true
}

func profileSearchedNeeds(profile *ActorProfile, needs scrapeNeeds) bool {
	if profile == nil {
		return false
	}
	if needs.image && !profile.SearchedImage {
		return false
	}
	if needs.biography && !profile.SearchedBiography {
		return false
	}
	return true
}

func hasPortraitAndBiography(profile *ActorProfile) bool {
	return profileSatisfiesNeeds(profile, fullScrapeNeeds)
}

func (service *ProviderService) scrapeOneName(ctx context.Context, name string, needs scrapeNeeds) (*ActorProfile, error) {
	profiles := make([]ActorProfile, 0, 3)
	var failures []error
	pauseEncountered := false

	finish := func() *ActorProfile {
		merged := mergeActorProfiles(name, profilePointers(profiles)...)
		if merged != nil {
			merged.SearchedImage = merged.SearchedImage || needs.image
			merged.SearchedBiography = merged.SearchedBiography || needs.biography
		}
		return merged
	}

	recordProvider := func(providerName string, run func() (*ActorProfile, error)) *ActorProfile {
		p, err := run()
		if err != nil {
			fmt.Printf("%s 的来源 %s 查询失败：%v\n", name, providerName, err)
			failures = append(failures, fmt.Errorf("%s：%w", providerName, err))
			pauseEncountered = pauseEncountered || isBatchPauseError(err)
		}
		if p != nil {
			profiles = append(profiles, *p)
		}
		return p
	}

	// 1. Gfriends（本地 SQLite 索引，零公网 HTTP 开销）：头像第一来源。
	// 只需要简介时跳过本地索引查询。
	if needs.image {
		recordProvider("Gfriends", func() (*ActorProfile, error) {
			return service.scrapeGfriends(ctx, name)
		})
		if pauseEncountered {
			return finish(), &providerScrapeError{errors: failures}
		}
	}

	merged := mergeActorProfiles(name, profilePointers(profiles)...)

	// 2. JavDB（公网 HTTP）：仅提供头像，不提供简介。
	// 已有头像或本次不需要头像时跳过 JavDB。
	hasImage := merged != nil && len(merged.ImageCandidates) > 0
	if needs.image && !hasImage {
		recordProvider("JavDB", func() (*ActorProfile, error) {
			return scrapeJavDB(ctx, service.upstream, name)
		})
		merged = mergeActorProfiles(name, profilePointers(profiles)...)
		if pauseEncountered {
			return finish(), &providerScrapeError{errors: failures}
		}
	}

	// 3. Wikidata（公网 HTTP）：只在仍缺所需头像或简介时查询。
	needImage := needs.image && (merged == nil || len(merged.ImageCandidates) == 0)
	needBiography := needs.biography && (merged == nil || strings.TrimSpace(merged.Biography) == "")
	if needImage || needBiography {
		recordProvider("Wikidata", func() (*ActorProfile, error) {
			return scrapeWikidata(ctx, service.upstream, name)
		})
		merged = mergeActorProfiles(name, profilePointers(profiles)...)
		if pauseEncountered {
			return finish(), &providerScrapeError{errors: failures}
		}
	}

	if len(profiles) == 0 {
		if len(failures) > 0 {
			return nil, &providerScrapeError{errors: failures}
		}
		return nil, nil
	}
	merged = finish()

	// 若所需字段已完整，忽略已被更优来源覆盖的次要来源偶发错误。
	if len(failures) > 0 && (!profileSatisfiesNeeds(merged, needs) || pauseEncountered) {
		return merged, &providerScrapeError{errors: failures}
	}
	return merged, nil
}

func profilePointers(profiles []ActorProfile) []*ActorProfile {
	result := make([]*ActorProfile, 0, len(profiles))
	for index := range profiles {
		result = append(result, &profiles[index])
	}
	return result
}

func mergeActorProfiles(name string, profiles ...*ActorProfile) *ActorProfile {
	merged := &ActorProfile{Name: name}
	seenImages := make(map[string]bool)
	for _, profile := range profiles {
		if profile == nil {
			continue
		}
		merged.Aliases = append(merged.Aliases, profile.Aliases...)
		merged.SourceURLs = append(merged.SourceURLs, profile.SourceURLs...)
		merged.SourceNames = append(merged.SourceNames, profile.SourceNames...)
		candidates := profile.ImageCandidates
		if len(candidates) == 0 && strings.TrimSpace(profile.ImageURL) != "" {
			source := firstNonempty(strings.Join(profile.SourceNames, ", "), "未知来源")
			candidates = []PortraitCandidate{{URL: profile.ImageURL, Source: source}}
		}
		for _, candidate := range candidates {
			candidate.URL = strings.TrimSpace(candidate.URL)
			if candidate.URL == "" || seenImages[candidate.URL] {
				continue
			}
			seenImages[candidate.URL] = true
			if candidate.Source == "" {
				candidate.Source = firstNonempty(strings.Join(profile.SourceNames, ", "), "未知来源")
			}
			merged.ImageCandidates = append(merged.ImageCandidates, candidate)
		}
		if merged.ImageURL == "" && len(merged.ImageCandidates) > 0 {
			merged.ImageURL = merged.ImageCandidates[0].URL
		}
		if merged.Biography == "" {
			merged.Biography = strings.TrimSpace(profile.Biography)
			if merged.Biography != "" {
				merged.BiographySource = firstNonempty(profile.BiographySource, strings.Join(profile.SourceNames, ", "))
			}
		}
		if merged.Birthday == "" {
			merged.Birthday = profile.Birthday
		}
		merged.SearchedImage = merged.SearchedImage || profile.SearchedImage
		merged.SearchedBiography = merged.SearchedBiography || profile.SearchedBiography
	}
	merged.Aliases, merged.SourceURLs, merged.SourceNames = unique(merged.Aliases), unique(merged.SourceURLs), unique(merged.SourceNames)
	if len(merged.ImageCandidates) == 0 && strings.TrimSpace(merged.Biography) == "" {
		return nil
	}
	return merged
}

func scrapeWikidata(ctx context.Context, upstream *Upstream, name string) (*ActorProfile, error) {
	type searchItem struct {
		ID      string   `json:"id"`
		Label   string   `json:"label"`
		Aliases []string `json:"aliases"`
	}
	var matched []searchItem
	var searchFailures []error
	for _, language := range []string{"zh", "ja", "en"} {
		query := url.Values{"action": {"wbsearchentities"}, "search": {name}, "language": {language}, "format": {"json"}, "limit": {"5"}}
		address := "https://www.wikidata.org/w/api.php?" + query.Encode()
		body, err := upstream.Get(ctx, address, map[string]string{
			"Accept": "application/json", "User-Agent": "fnactor/0.5 (https://github.com/biaobiaobiao108/fnos-actor-scraper)",
		}, defaultBodyLimit)
		if err != nil {
			searchFailures = append(searchFailures, fmt.Errorf("Wikidata %s 搜索：%w", language, err))
			continue
		}
		var response struct {
			Search []searchItem `json:"search"`
		}
		if err := json.Unmarshal(body, &response); err != nil {
			return nil, err
		}
		matched = matched[:0]
		for _, candidate := range response.Search {
			if normalizeName(candidate.Label) == normalizeName(name) || containsExact(candidate.Aliases, name) {
				matched = append(matched, candidate)
			}
		}
		if len(matched) > 0 {
			break
		}
	}
	entities := make(map[string]searchItem, len(matched))
	for _, candidate := range matched {
		if candidate.ID != "" {
			entities[candidate.ID] = candidate
		}
	}
	if len(entities) != 1 {
		if len(searchFailures) > 0 {
			return nil, &providerScrapeError{errors: searchFailures}
		}
		return nil, nil
	}
	var candidate searchItem
	for _, candidate = range entities {
	}
	entityURL := "https://www.wikidata.org/wiki/Special:EntityData/" + url.PathEscape(candidate.ID) + ".json"
	body, err := upstream.Get(ctx, entityURL, map[string]string{
		"Accept": "application/json", "User-Agent": "fnactor/0.5 (https://github.com/biaobiaobiao108/fnos-actor-scraper)",
	}, defaultBodyLimit)
	if err != nil {
		return nil, err
	}
	var response struct {
		Entities map[string]struct {
			Descriptions map[string]struct {
				Value string `json:"value"`
			} `json:"descriptions"`
			Aliases map[string][]struct {
				Value string `json:"value"`
			} `json:"aliases"`
			Claims map[string][]struct {
				MainSnak struct {
					DataValue struct {
						Value json.RawMessage `json:"value"`
					} `json:"datavalue"`
				} `json:"mainsnak"`
			} `json:"claims"`
		} `json:"entities"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	entity, exists := response.Entities[candidate.ID]
	if !exists {
		return nil, nil
	}
	biography := ""
	for _, language := range []string{"zh", "ja", "en"} {
		if value := strings.TrimSpace(entity.Descriptions[language].Value); value != "" {
			biography = value
			break
		}
	}
	filename := ""
	if statements := entity.Claims["P18"]; len(statements) > 0 {
		_ = json.Unmarshal(statements[0].MainSnak.DataValue.Value, &filename)
	}
	imageURL := ""
	var imageErr error
	if filename != "" {
		imageURL, imageErr = wikimediaThumbnailURL(ctx, upstream, filename)
	}
	aliases := make([]string, 0, len(entity.Aliases["zh"])+len(entity.Aliases["ja"])+1)
	if candidate.Label != name {
		aliases = append(aliases, candidate.Label)
	}
	for _, language := range []string{"zh", "ja", "en"} {
		for _, alias := range entity.Aliases[language] {
			aliases = append(aliases, alias.Value)
		}
	}
	sourceURLs := []string{"https://www.wikidata.org/wiki/" + candidate.ID}
	if filename != "" {
		sourceURLs = append(sourceURLs, "https://commons.wikimedia.org/wiki/File:"+url.PathEscape(filename))
	}
	if biography == "" && imageURL == "" {
		return nil, imageErr
	}
	biographySource := ""
	if biography != "" {
		biographySource = "Wikidata"
	}
	profile := &ActorProfile{Name: name, Aliases: unique(aliases), ImageURL: imageURL, Biography: biography,
		BiographySource: biographySource,
		SourceURLs:      sourceURLs, SourceNames: []string{"Wikidata"}}
	return profile, imageErr
}

func wikimediaThumbnailURL(ctx context.Context, upstream *Upstream, filename string) (string, error) {
	query := url.Values{"action": {"query"}, "titles": {"File:" + filename}, "prop": {"imageinfo"}, "iiprop": {"url"}, "iiurlwidth": {"640"}, "format": {"json"}, "formatversion": {"2"}}
	var response struct {
		Query struct {
			Pages []struct {
				ImageInfo []struct {
					ThumbURL string `json:"thumburl"`
				} `json:"imageinfo"`
			} `json:"pages"`
		} `json:"query"`
	}
	if err := fetchJSON(ctx, upstream, "https://commons.wikimedia.org/w/api.php?"+query.Encode(), &response); err != nil {
		return "", err
	}
	for _, page := range response.Query.Pages {
		if len(page.ImageInfo) > 0 && page.ImageInfo[0].ThumbURL != "" {
			return page.ImageInfo[0].ThumbURL, nil
		}
	}
	return "", fmt.Errorf("Wikimedia Commons 未返回缩放头像")
}

func containsExact(values []string, expected string) bool {
	for _, value := range values {
		if normalizeName(value) == normalizeName(expected) {
			return true
		}
	}
	return false
}

func (service *ProviderService) scrapeGfriends(ctx context.Context, name string) (*ActorProfile, error) {
	db, err := service.loadGfriendsIndex(ctx)
	if err != nil {
		return nil, err
	}
	normalized := gfriendsNormalizeName(gfriendsImageName(name))
	// One statement gives a consistent snapshot even while another actor refreshes
	// the index. Count all identities before limiting portrait fallback paths.
	rows, err := db.QueryContext(ctx, `SELECT image_path,
		(SELECT COUNT(DISTINCT portrait_identity) FROM gfriends_aliases WHERE name_norm = ?)
		FROM gfriends_aliases WHERE name_norm = ? ORDER BY image_path LIMIT ?`, normalized, normalized, maxGfriendsPortraitCandidates)
	if err != nil {
		return nil, fmt.Errorf("查询 Gfriends 名称索引失败：%w", err)
	}
	defer rows.Close()
	paths := make([]string, 0, maxGfriendsPortraitCandidates)
	for rows.Next() {
		var path string
		var identities int
		if err := rows.Scan(&path, &identities); err != nil {
			return nil, fmt.Errorf("读取 Gfriends 名称索引失败：%w", err)
		}
		if identities > 1 && len(paths) == 0 {
			fmt.Printf("%s 在 Gfriends 中匹配到不同头像姓名，按路径顺序尝试可用头像\n", name)
		}
		paths = append(paths, path)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取 Gfriends 名称索引失败：%w", err)
	}
	if len(paths) == 0 {
		return nil, nil
	}
	imageURL := gfriendsRawURL(paths[0])
	profile := &ActorProfile{Name: name, Aliases: []string{}, ImageURL: imageURL, SourceURLs: []string{gfriendsTreeURL}, SourceNames: []string{"Gfriends"}}
	for _, path := range paths {
		address := gfriendsRawURL(path)
		profile.ImageCandidates = append(profile.ImageCandidates, PortraitCandidate{URL: address, Source: "Gfriends"})
		profile.SourceURLs = append(profile.SourceURLs, address)
	}
	return profile, nil
}

func gfriendsRawURL(path string) string {
	parts := strings.SplitN(path, "?", 2)
	segments := strings.Split(parts[0], "/")
	for index, segment := range segments {
		segments[index] = url.PathEscape(segment)
	}
	result := "https://raw.githubusercontent.com/gfriends/gfriends/master/" + strings.Join(segments, "/")
	if len(parts) == 2 {
		result += "?" + parts[1]
	}
	return result
}

func scrapeJavDB(ctx context.Context, upstream *Upstream, name string) (*ActorProfile, error) {
	baseURL, err := javDBBase()
	if err != nil {
		return nil, err
	}
	query := url.Values{"f": {"actor"}, "q": {name}}
	searchURL := strings.TrimRight(baseURL, "/") + "/search?" + query.Encode()
	html, err := fetchText(ctx, upstream, searchURL)
	if err != nil {
		return nil, err
	}
	document, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil, err
	}
	type candidate struct {
		pageURL, imageURL string
		aliases           []string
	}
	candidates := make(map[string]candidate)
	document.Find("a[href^='/actors/']").Each(func(_ int, selection *goquery.Selection) {
		classes, _ := selection.Attr("class")
		if containsExact(strings.Fields(classes), "navbar-item") {
			return
		}
		aliases := strings.Split(selection.AttrOr("title", ""), ",")
		if !containsExact(aliases, name) {
			return
		}
		imageURL := selection.Find("img.avatar").First().AttrOr("src", "")
		if imageURL == "" || strings.Contains(imageURL, "/images/actor_unknow.") {
			return
		}
		pageURL, err := resolveJavDBURL(selection.AttrOr("href", ""))
		if err != nil {
			return
		}
		page, err := url.Parse(pageURL)
		base, _ := url.Parse(baseURL)
		if err != nil || page.Hostname() != base.Hostname() {
			return
		}
		imageURL, err = resolveJavDBURL(imageURL)
		if err != nil {
			return
		}
		image, err := url.Parse(imageURL)
		if err != nil || !isPublicHost(image.Hostname()) ||
			(image.Hostname() != base.Hostname() && image.Hostname() != "jdbstatic.com" && !strings.HasSuffix(image.Hostname(), ".jdbstatic.com")) {
			return
		}
		for index := range aliases {
			aliases[index] = strings.TrimSpace(aliases[index])
		}
		candidates[pageURL] = candidate{pageURL: pageURL, imageURL: imageURL, aliases: unique(aliases)}
	})
	if len(candidates) != 1 {
		return nil, nil
	}
	var match candidate
	for _, match = range candidates {
	}
	return &ActorProfile{Name: name, Aliases: match.aliases, ImageURL: match.imageURL,
		SourceURLs: []string{match.pageURL, match.imageURL}, SourceNames: []string{"JavDB"}}, nil
}

func resolveJavDBURL(value string) (string, error) {
	target, err := url.Parse(strings.TrimSpace(value))
	if err != nil {
		return "", err
	}
	baseURL, err := javDBBase()
	if err != nil {
		return "", err
	}
	base, _ := url.Parse(baseURL)
	resolved := base.ResolveReference(target)
	if resolved.Scheme != "https" || resolved.Hostname() == "" || !isPublicHost(resolved.Hostname()) {
		return "", fmt.Errorf("JavDB 返回了不安全的链接")
	}
	return resolved.String(), nil
}

func javDBBase() (string, error) {
	value := strings.TrimRight(strings.TrimSpace(getenv("JAVDB_BASE_URL", defaultJavDBBaseURL)), "/")
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || !isPublicHost(parsed.Hostname()) || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("JAVDB_BASE_URL 必须是公网 HTTPS 基础地址")
	}
	return value, nil
}
