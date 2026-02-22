package srv

import (
	"encoding/json"
	"fmt"
	html_pkg "html"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html/charset"
)

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

// JobListing represents a single parsed job posting.
type JobListing struct {
	Title          string            `json:"title"`
	Description    string            `json:"description"`
	Requirements   string            `json:"requirements"`
	Location       string            `json:"location"`
	EmploymentType string            `json:"employment_type"`
	Department     string            `json:"department"`
	URL            string            `json:"url"`
	Salary         string            `json:"salary"`
	RawFields      map[string]string `json:"raw_fields,omitempty"`
}

// ScrapeResult is the envelope returned by ScrapeCareerPage.
type ScrapeResult struct {
	Jobs      []JobListing `json:"jobs"`
	SourceURL string       `json:"source_url"`
	ScrapedAt string       `json:"scraped_at"`
	Platform  string       `json:"platform"`
	Error     string       `json:"error,omitempty"`
}

// ---------------------------------------------------------------------------
// Platform detection
// ---------------------------------------------------------------------------

type platform string

const (
	platformHRMOS      platform = "hrmos"
	platformSNAR       platform = "snar"
	platformAXOL       platform = "axol"
	platformLever      platform = "lever"
	platformGreenhouse platform = "greenhouse"
	platformGeneric    platform = "generic"
)

func detectPlatform(rawURL string) platform {
	switch {
	case strings.Contains(rawURL, "hrmos.co") || strings.Contains(rawURL, "herp.cloud") || strings.Contains(rawURL, "herp.careers"):
		return platformHRMOS
	case strings.Contains(rawURL, "snar.jp"):
		return platformSNAR
	case strings.Contains(rawURL, "axol.jp"):
		return platformAXOL
	case strings.Contains(rawURL, "lever.co"):
		return platformLever
	case strings.Contains(rawURL, "greenhouse.io"):
		return platformGreenhouse
	default:
		return platformGeneric
	}
}

// ---------------------------------------------------------------------------
// Shared HTTP helpers
// ---------------------------------------------------------------------------

const (
	maxDetailPages = 50
	concurrency    = 3
	delayBetween   = 500 * time.Millisecond
	userAgent      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36"
)

func newHTTPClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{
		Timeout: 30 * time.Second,
		Jar:     jar,
	}
}

func fetchDocument(client *http.Client, targetURL string) (*goquery.Document, error) {
	req, err := http.NewRequest(http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Language", "ja,en;q=0.9")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", targetURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: status %d", targetURL, resp.StatusCode)
	}

	// Handle character encoding (Shift_JIS, EUC-JP, etc.)
	utfReader, err := charset.NewReader(resp.Body, resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, fmt.Errorf("charset reader: %w", err)
	}

	doc, err := goquery.NewDocumentFromReader(utfReader)
	if err != nil {
		return nil, fmt.Errorf("parse html: %w", err)
	}
	return doc, nil
}

// ---------------------------------------------------------------------------
// Text cleaning
// ---------------------------------------------------------------------------

var multiBlank = regexp.MustCompile(`\n{3,}`)

func cleanText(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = multiBlank.ReplaceAllString(s, "\n\n")
	return s
}

// ---------------------------------------------------------------------------
// Japanese field-name mapping
// ---------------------------------------------------------------------------

type fieldMapping struct {
	patterns []string
	assign   func(*JobListing, string)
}

var jaFieldMappings = []fieldMapping{
	{[]string{"職種名", "職種", "ポジション", "募集職種", "Job Title", "Position"},
		func(j *JobListing, v string) { j.Title = v }},
	{[]string{"業務内容", "仕事内容", "職務内容", "業務概要", "仕事の内容", "Job Description", "Description"},
		func(j *JobListing, v string) { j.Description = v }},
	{[]string{"応募資格", "必須要件", "必要なスキル", "求める人材", "応募条件", "Requirements", "Qualifications"},
		func(j *JobListing, v string) { j.Requirements = v }},
	{[]string{"勤務地", "就業場所", "勤務場所", "Location"},
		func(j *JobListing, v string) { j.Location = v }},
	{[]string{"給与", "年収", "報酬", "想定年収", "給与・報酬", "Salary", "Compensation"},
		func(j *JobListing, v string) { j.Salary = v }},
	{[]string{"雇用形態", "契約形態", "Employment Type"},
		func(j *JobListing, v string) { j.EmploymentType = v }},
	{[]string{"部署", "部門", "所属", "配属先", "Department"},
		func(j *JobListing, v string) { j.Department = v }},
}

func mapField(job *JobListing, label, value string) bool {
	norm := strings.TrimSpace(label)
	for _, fm := range jaFieldMappings {
		for _, p := range fm.patterns {
			if strings.Contains(norm, p) {
				fm.assign(job, cleanText(value))
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// JSON-LD parsing (JobPosting schema)
// ---------------------------------------------------------------------------

type jsonLDJobPosting struct {
	Context        interface{} `json:"@context"`
	Type           string      `json:"@type"`
	Title          string      `json:"title"`
	Name           string      `json:"name"`
	Description    string      `json:"description"`
	Qualifications string      `json:"qualifications"`
	JobLocation    interface{} `json:"jobLocation"`
	BaseSalary     *struct {
		Value interface{} `json:"value"`
	} `json:"baseSalary"`
	EmploymentType interface{} `json:"employmentType"`
	URL            string      `json:"url"`
}

// stripHTML removes HTML tags and returns clean text.
func stripHTML(s string) string {
	if !strings.Contains(s, "<") {
		return s
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(s))
	if err != nil {
		return s
	}
	return doc.Text()
}

// extractLocationFromLD extracts a human-readable location from JSON-LD jobLocation.
func extractLocationFromLD(loc interface{}) string {
	if loc == nil {
		return ""
	}
	// Could be a single object or array
	switch v := loc.(type) {
	case map[string]interface{}:
		return locationFromMap(v)
	case []interface{}:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]interface{}); ok {
				if l := locationFromMap(m); l != "" {
					parts = append(parts, l)
				}
			}
		}
		return strings.Join(parts, "; ")
	case string:
		return v
	default:
		return fmt.Sprintf("%v", v)
	}
}

func locationFromMap(m map[string]interface{}) string {
	// Check for "address" sub-object
	if addr, ok := m["address"]; ok {
		switch a := addr.(type) {
		case map[string]interface{}:
			return buildAddressString(a)
		case string:
			return a
		}
	}
	// Direct address fields
	return buildAddressString(m)
}

func buildAddressString(m map[string]interface{}) string {
	var parts []string
	for _, key := range []string{"addressLocality", "addressRegion", "addressCountry"} {
		if v, ok := m[key]; ok {
			s := fmt.Sprintf("%v", v)
			if s != "" && s != "<nil>" {
				parts = append(parts, s)
			}
		}
	}
	if len(parts) == 0 {
		// Fallback: try "name"
		if name, ok := m["name"]; ok {
			return fmt.Sprintf("%v", name)
		}
	}
	return strings.Join(parts, ", ")
}

func parseJSONLD(doc *goquery.Document, pageURL string) []JobListing {
	var jobs []JobListing
	doc.Find(`script[type="application/ld+json"]`).Each(func(_ int, s *goquery.Selection) {
		raw := s.Text()

		// Try single object
		var single jsonLDJobPosting
		if err := json.Unmarshal([]byte(raw), &single); err == nil && isJobPosting(single.Type) {
			jobs = append(jobs, jobFromLD(single, pageURL))
			return
		}

		// Try array
		var arr []jsonLDJobPosting
		if err := json.Unmarshal([]byte(raw), &arr); err == nil {
			for _, item := range arr {
				if isJobPosting(item.Type) {
					jobs = append(jobs, jobFromLD(item, pageURL))
				}
			}
			return
		}

		// Try @graph wrapper
		var graph struct {
			Graph []jsonLDJobPosting `json:"@graph"`
		}
		if err := json.Unmarshal([]byte(raw), &graph); err == nil {
			for _, item := range graph.Graph {
				if isJobPosting(item.Type) {
					jobs = append(jobs, jobFromLD(item, pageURL))
				}
			}
		}
	})
	return jobs
}

func isJobPosting(t string) bool {
	return t == "JobPosting" || t == "schema:JobPosting" ||
		strings.HasSuffix(t, "/JobPosting")
}

func jobFromLD(ld jsonLDJobPosting, pageURL string) JobListing {
	title := ld.Title
	if title == "" {
		title = ld.Name
	}
	job := JobListing{
		Title:       cleanText(stripHTML(title)),
		Description: cleanText(stripHTML(ld.Description)),
		URL:         ld.URL,
	}
	if job.URL == "" {
		job.URL = pageURL
	}
	if ld.Qualifications != "" {
		job.Requirements = cleanText(stripHTML(ld.Qualifications))
	}
	job.Location = extractLocationFromLD(ld.JobLocation)
	if ld.BaseSalary != nil {
		job.Salary = fmt.Sprintf("%v", ld.BaseSalary.Value)
	}
	switch et := ld.EmploymentType.(type) {
	case string:
		job.EmploymentType = et
	case []interface{}:
		var parts []string
		for _, v := range et {
			parts = append(parts, fmt.Sprintf("%v", v))
		}
		job.EmploymentType = strings.Join(parts, ", ")
	}
	return job
}

// ---------------------------------------------------------------------------
// Generic HTML field extraction (dl/dt/dd and table th/td)
// ---------------------------------------------------------------------------

func parseDefinitionLists(doc *goquery.Document, pageURL string) []JobListing {
	var jobs []JobListing

	// Collect from all dl elements on the page as one job per dl
	doc.Find("dl").Each(func(_ int, dl *goquery.Selection) {
		job := JobListing{URL: pageURL, RawFields: make(map[string]string)}
		var matched int
		dl.Find("dt").Each(func(_ int, dt *goquery.Selection) {
			dd := dt.Next()
			if !dd.Is("dd") {
				return
			}
			label := cleanText(dt.Text())
			value := cleanText(dd.Text())
			if label == "" || value == "" {
				return
			}
			if mapField(&job, label, value) {
				matched++
			} else {
				job.RawFields[label] = value
			}
		})
		if matched > 0 {
			if len(job.RawFields) == 0 {
				job.RawFields = nil
			}
			jobs = append(jobs, job)
		}
	})
	return jobs
}

func parseTableRows(doc *goquery.Document, pageURL string) []JobListing {
	var jobs []JobListing

	doc.Find("table").Each(func(_ int, tbl *goquery.Selection) {
		job := JobListing{URL: pageURL, RawFields: make(map[string]string)}
		var matched int
		tbl.Find("tr").Each(func(_ int, tr *goquery.Selection) {
			th := tr.Find("th").First()
			td := tr.Find("td").First()
			if th.Length() == 0 || td.Length() == 0 {
				return
			}
			label := cleanText(th.Text())
			value := cleanText(td.Text())
			if label == "" || value == "" {
				return
			}
			if mapField(&job, label, value) {
				matched++
			} else {
				job.RawFields[label] = value
			}
		})
		if matched > 0 {
			if len(job.RawFields) == 0 {
				job.RawFields = nil
			}
			jobs = append(jobs, job)
		}
	})
	return jobs
}

// extractHeadingTitle attempts to pull a job title from the page heading.
func extractHeadingTitle(doc *goquery.Document) string {
	for _, sel := range []string{"h1.job-title", "h1.JobTitle", ".job-title", "h1"} {
		if t := cleanText(doc.Find(sel).First().Text()); t != "" {
			return t
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Link collection helpers
// ---------------------------------------------------------------------------

func resolveURL(base, ref string) string {
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

func collectJobLinks(doc *goquery.Document, baseURL string, selectors []string) []string {
	seen := make(map[string]bool)
	var links []string
	for _, sel := range selectors {
		doc.Find(sel).Each(func(_ int, s *goquery.Selection) {
			href, exists := s.Attr("href")
			if !exists || href == "" || href == "#" {
				return
			}
			abs := resolveURL(baseURL, href)
			if !seen[abs] {
				seen[abs] = true
				links = append(links, abs)
			}
		})
	}
	if len(links) > maxDetailPages {
		links = links[:maxDetailPages]
	}
	return links
}

// ---------------------------------------------------------------------------
// Concurrent detail-page fetcher
// ---------------------------------------------------------------------------

func fetchDetailPages(
	client *http.Client,
	links []string,
	parseFn func(*goquery.Document, string) []JobListing,
) []JobListing {
	type result struct {
		jobs []JobListing
		err  error
		url  string
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		allJobs []JobListing
		sem     = make(chan struct{}, concurrency)
	)

	for i, link := range links {
		if i > 0 {
			time.Sleep(delayBetween)
		}
		wg.Add(1)
		go func(u string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			doc, err := fetchDocument(client, u)
			if err != nil {
				slog.Warn("scraper: failed to fetch detail page", "url", u, "error", err)
				return
			}
			jobs := parseFn(doc, u)
			mu.Lock()
			allJobs = append(allJobs, jobs...)
			mu.Unlock()
		}(link)
	}
	wg.Wait()
	return allJobs
}

// ---------------------------------------------------------------------------
// Platform-specific parsers
// ---------------------------------------------------------------------------

// --- HRMOS / HERP ---------------------------------------------------------

func scrapeHRMOS(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	// Try JSON-LD first.
	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	// Check if this is a list page with links to individual jobs.
	links := collectJobLinks(doc, pageURL, []string{
		`a[href*="/jobs/"]`,
		`.job-list a`,
		`.JobList a`,
		`.JobList__item a`,
		`.recruit-list a`,
	})
	if len(links) > 0 {
		return fetchDetailPages(client, links, parseHRMOSDetail)
	}

	// Treat as single detail page.
	return parseHRMOSDetail(doc, pageURL)
}

func parseHRMOSDetail(doc *goquery.Document, pageURL string) []JobListing {
	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	job := JobListing{URL: pageURL, RawFields: make(map[string]string)}

	// Title from heading.
	for _, sel := range []string{".job-title", ".JobTitle", ".job-detail__title", "h1"} {
		if t := cleanText(doc.Find(sel).First().Text()); t != "" {
			job.Title = t
			break
		}
	}

	// Description from body block.
	for _, sel := range []string{".job-body", ".JobBody", ".job-detail__body", ".job-description"} {
		if t := cleanText(doc.Find(sel).First().Text()); t != "" {
			job.Description = t
			break
		}
	}

	// Try DL/table fields.
	var matched int
	doc.Find("dl dt").Each(func(_ int, dt *goquery.Selection) {
		dd := dt.Next()
		if !dd.Is("dd") {
			return
		}
		if mapField(&job, dt.Text(), dd.Text()) {
			matched++
		} else {
			label := cleanText(dt.Text())
			if label != "" {
				job.RawFields[label] = cleanText(dd.Text())
			}
		}
	})
	doc.Find("table tr").Each(func(_ int, tr *goquery.Selection) {
		th := tr.Find("th").First()
		td := tr.Find("td").First()
		if th.Length() == 0 || td.Length() == 0 {
			return
		}
		if mapField(&job, th.Text(), td.Text()) {
			matched++
		} else {
			label := cleanText(th.Text())
			if label != "" {
				job.RawFields[label] = cleanText(td.Text())
			}
		}
	})

	if len(job.RawFields) == 0 {
		job.RawFields = nil
	}
	if job.Title == "" && job.Description == "" && matched == 0 {
		return nil
	}
	return []JobListing{job}
}

// --- SNAR -----------------------------------------------------------------

func scrapeSNAR(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	// Check for list page.
	links := collectJobLinks(doc, pageURL, []string{
		`.recruit-list a`,
		`.job-item a`,
		`a[href*="detail"]`,
		`a[href*="job"]`,
	})
	if len(links) > 0 {
		return fetchDetailPages(client, links, parseSNARDetail)
	}

	return parseSNARDetail(doc, pageURL)
}

func parseSNARDetail(doc *goquery.Document, pageURL string) []JobListing {
	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	// SNAR often uses dt/dd pairs.
	jobs := parseDefinitionLists(doc, pageURL)
	if len(jobs) > 0 {
		for i := range jobs {
			if jobs[i].Title == "" {
				jobs[i].Title = extractHeadingTitle(doc)
			}
		}
		return jobs
	}

	// Fall back to table.
	jobs = parseTableRows(doc, pageURL)
	if len(jobs) > 0 {
		for i := range jobs {
			if jobs[i].Title == "" {
				jobs[i].Title = extractHeadingTitle(doc)
			}
		}
		return jobs
	}

	return nil
}

// --- AXOL -----------------------------------------------------------------

func scrapeAXOL(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	links := collectJobLinks(doc, pageURL, []string{
		`a[href*="job"]`,
		`a[href*="detail"]`,
		`.job-list a`,
	})
	if len(links) > 0 {
		return fetchDetailPages(client, links, parseAXOLDetail)
	}

	return parseAXOLDetail(doc, pageURL)
}

func parseAXOLDetail(doc *goquery.Document, pageURL string) []JobListing {
	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	// AXOL uses th/td and dt/dd.
	jobs := parseTableRows(doc, pageURL)
	if len(jobs) == 0 {
		jobs = parseDefinitionLists(doc, pageURL)
	}
	for i := range jobs {
		if jobs[i].Title == "" {
			jobs[i].Title = extractHeadingTitle(doc)
		}
	}
	if len(jobs) > 0 {
		return jobs
	}
	return nil
}

// --- Lever ----------------------------------------------------------------

func scrapeLever(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	// Lever list pages have .posting elements with links.
	links := collectJobLinks(doc, pageURL, []string{
		`.posting a.posting-title`,
		`.posting-title a`,
		`a[href*="/jobs/"]`,
	})
	if len(links) > 0 {
		return fetchDetailPages(client, links, parseLeverDetail)
	}

	return parseLeverDetail(doc, pageURL)
}

func parseLeverDetail(doc *goquery.Document, pageURL string) []JobListing {
	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	job := JobListing{URL: pageURL}
	job.Title = cleanText(doc.Find(".posting-headline h2").First().Text())
	if job.Title == "" {
		job.Title = extractHeadingTitle(doc)
	}

	// Lever uses .posting-categories for metadata.
	doc.Find(".posting-categories .sort-by-team .posting-category").Each(func(_ int, s *goquery.Selection) {
		job.Department = cleanText(s.Text())
	})
	doc.Find(".posting-categories .sort-by-location .posting-category").Each(func(_ int, s *goquery.Selection) {
		job.Location = cleanText(s.Text())
	})
	doc.Find(".posting-categories .sort-by-commitment .posting-category").Each(func(_ int, s *goquery.Selection) {
		job.EmploymentType = cleanText(s.Text())
	})

	// Collect all .section-wrapper content.
	var descParts []string
	doc.Find(".section-wrapper").Each(func(_ int, s *goquery.Selection) {
		heading := cleanText(s.Find("h3").Text())
		body := cleanText(s.Find(".content").Text())
		if body == "" {
			body = cleanText(s.Find("ul").Text())
		}
		if heading != "" && body != "" {
			descParts = append(descParts, heading+"\n"+body)
		}
	})
	job.Description = strings.Join(descParts, "\n\n")

	if job.Title == "" && job.Description == "" {
		return nil
	}
	return []JobListing{job}
}

// --- Greenhouse -----------------------------------------------------------

func scrapeGreenhouse(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	// Greenhouse modern pages are SPAs that load from boards-api.greenhouse.io.
	// Extract the board token from the URL or page content.
	boardToken := extractGreenhouseBoardToken(pageURL, doc)
	if boardToken != "" {
		if jobs := fetchGreenhouseAPI(client, boardToken, pageURL); len(jobs) > 0 {
			return jobs
		}
	}

	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	// Old-style Greenhouse pages with server-rendered HTML.
	links := collectJobLinks(doc, pageURL, []string{
		`.opening a`,
		`a[href*="/jobs/"]`,
	})
	if len(links) > 0 {
		return fetchDetailPages(client, links, parseGreenhouseDetail)
	}

	return parseGreenhouseDetail(doc, pageURL)
}

func extractGreenhouseBoardToken(pageURL string, doc *goquery.Document) string {
	// URL pattern: job-boards.greenhouse.io/{token} or boards.greenhouse.io/{token}
	parsed, err := url.Parse(pageURL)
	if err != nil {
		return ""
	}
	if strings.Contains(parsed.Host, "greenhouse.io") {
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		if len(parts) > 0 && parts[0] != "" {
			return parts[0]
		}
	}
	// Try to find it in the page's API preload links
	var token string
	doc.Find(`link[href*="boards-api.greenhouse.io"]`).Each(func(_ int, s *goquery.Selection) {
		href, _ := s.Attr("href")
		// href like https://boards-api.greenhouse.io/v1/boards/{token}/...
		if idx := strings.Index(href, "/boards/"); idx >= 0 {
			rest := href[idx+len("/boards/"):]
			if slashIdx := strings.Index(rest, "/"); slashIdx > 0 {
				token = rest[:slashIdx]
			}
		}
	})
	return token
}

type greenhouseAPIJob struct {
	Title    string `json:"title"`
	Location struct {
		Name string `json:"name"`
	} `json:"location"`
	AbsoluteURL string `json:"absolute_url"`
	Content     string `json:"content"`
	Departments []struct {
		Name string `json:"name"`
	} `json:"departments"`
}

type greenhouseAPIResp struct {
	Jobs []greenhouseAPIJob `json:"jobs"`
}

func fetchGreenhouseAPI(client *http.Client, boardToken, pageURL string) []JobListing {
	apiURL := fmt.Sprintf("https://boards-api.greenhouse.io/v1/boards/%s/jobs?content=true", boardToken)
	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		slog.Warn("greenhouse api: build request", "error", err)
		return nil
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		slog.Warn("greenhouse api: fetch", "error", err)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		slog.Warn("greenhouse api: status", "status", resp.StatusCode)
		return nil
	}

	var apiResp greenhouseAPIResp
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		slog.Warn("greenhouse api: decode", "error", err)
		return nil
	}

	var jobs []JobListing
	for _, aj := range apiResp.Jobs {
		job := JobListing{
			Title:    cleanText(aj.Title),
			Location: cleanText(aj.Location.Name),
			URL:      aj.AbsoluteURL,
		}
		if len(aj.Departments) > 0 {
			job.Department = aj.Departments[0].Name
		}
		// Content is HTML-escaped HTML; unescape then strip tags.
		if aj.Content != "" {
			unescaped := html_pkg.UnescapeString(aj.Content)
			job.Description = cleanText(stripHTML(unescaped))
		}
		jobs = append(jobs, job)
	}

	slog.Info("greenhouse api: fetched jobs", "count", len(jobs), "board", boardToken)
	return jobs
}

func parseGreenhouseDetail(doc *goquery.Document, pageURL string) []JobListing {
	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	job := JobListing{URL: pageURL}
	job.Title = cleanText(doc.Find(".app-title").First().Text())
	if job.Title == "" {
		job.Title = extractHeadingTitle(doc)
	}
	job.Location = cleanText(doc.Find(".location").First().Text())

	for _, sel := range []string{"#content", ".content", ".job-description"} {
		if t := cleanText(doc.Find(sel).First().Text()); t != "" {
			job.Description = t
			break
		}
	}

	if job.Title == "" && job.Description == "" {
		return nil
	}
	return []JobListing{job}
}

// ---------------------------------------------------------------------------
// Generic parser (fallback)
// ---------------------------------------------------------------------------

func scrapeGeneric(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	// 1. JSON-LD
	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	// 2. Definition lists
	if jobs := parseDefinitionLists(doc, pageURL); len(jobs) > 0 {
		for i := range jobs {
			if jobs[i].Title == "" {
				jobs[i].Title = extractHeadingTitle(doc)
			}
		}
		return jobs
	}

	// 3. Tables
	if jobs := parseTableRows(doc, pageURL); len(jobs) > 0 {
		for i := range jobs {
			if jobs[i].Title == "" {
				jobs[i].Title = extractHeadingTitle(doc)
			}
		}
		return jobs
	}

	// 4. Repeated sections: look for common card patterns
	if jobs := parseSectionCards(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	// 5. Look for links to detail pages and follow them.
	links := collectJobLinks(doc, pageURL, []string{
		`a[href*="job"]`,
		`a[href*="career"]`,
		`a[href*="recruit"]`,
		`a[href*="position"]`,
		`a[href*="detail"]`,
		`a[href*="entry"]`,
	})
	// Filter to keep only links under the same domain
	links = filterSameDomain(links, pageURL)
	if len(links) > 0 {
		return fetchDetailPages(client, links, genericDetailParser)
	}

	return nil
}

// filterSameDomain keeps only URLs that share the same host as the base URL.
func filterSameDomain(links []string, baseURL string) []string {
	base, err := url.Parse(baseURL)
	if err != nil {
		return links
	}
	var filtered []string
	for _, l := range links {
		u, err := url.Parse(l)
		if err != nil {
			continue
		}
		if u.Host == base.Host || u.Host == "" {
			filtered = append(filtered, l)
		}
	}
	return filtered
}

// genericDetailParser parses a single detail page with all available strategies.
func genericDetailParser(d *goquery.Document, u string) []JobListing {
	if jobs := parseJSONLD(d, u); len(jobs) > 0 {
		return jobs
	}
	if jobs := parseDefinitionLists(d, u); len(jobs) > 0 {
		for i := range jobs {
			if jobs[i].Title == "" {
				jobs[i].Title = extractHeadingTitle(d)
			}
		}
		return jobs
	}
	if jobs := parseTableRows(d, u); len(jobs) > 0 {
		for i := range jobs {
			if jobs[i].Title == "" {
				jobs[i].Title = extractHeadingTitle(d)
			}
		}
		return jobs
	}
	// Single page with just headings and content
	if jobs := parseSectionCards(d, u); len(jobs) > 0 {
		return jobs
	}
	return nil
}

// parseSectionCards tries to find repeated card/article elements that look like job listings.
func parseSectionCards(doc *goquery.Document, pageURL string) []JobListing {
	// Try common container selectors for job listing cards
	cardSelectors := []string{
		".job-item", ".job-card", ".position-item", ".vacancy",
		".recruit-item", ".career-item", ".opening",
		"article", ".post", "section.job",
		".list-item", ".card",
	}

	for _, sel := range cardSelectors {
		elems := doc.Find(sel)
		if elems.Length() < 2 {
			continue // Need at least 2 for it to be a "list"
		}

		var jobs []JobListing
		elems.Each(func(_ int, card *goquery.Selection) {
			job := JobListing{URL: pageURL, RawFields: make(map[string]string)}

			// Extract title from heading or link
			for _, hs := range []string{"h1", "h2", "h3", "h4", ".title", "a"} {
				if t := cleanText(card.Find(hs).First().Text()); t != "" {
					job.Title = t
					break
				}
			}

			// Extract link
			if href, exists := card.Find("a").First().Attr("href"); exists {
				job.URL = resolveURL(pageURL, href)
			}

			// Try to parse any dl/table inside the card
			var matched int
			card.Find("dl dt").Each(func(_ int, dt *goquery.Selection) {
				dd := dt.Next()
				if !dd.Is("dd") {
					return
				}
				if mapField(&job, dt.Text(), dd.Text()) {
					matched++
				} else {
					label := cleanText(dt.Text())
					if label != "" {
						job.RawFields[label] = cleanText(dd.Text())
					}
				}
			})

			card.Find("table tr").Each(func(_ int, tr *goquery.Selection) {
				th := tr.Find("th").First()
				td := tr.Find("td").First()
				if th.Length() == 0 || td.Length() == 0 {
					return
				}
				if mapField(&job, th.Text(), td.Text()) {
					matched++
				} else {
					label := cleanText(th.Text())
					if label != "" {
						job.RawFields[label] = cleanText(td.Text())
					}
				}
			})

			if len(job.RawFields) == 0 {
				job.RawFields = nil
			}
			if job.Title != "" {
				jobs = append(jobs, job)
			}
		})

		if len(jobs) > 0 {
			return jobs
		}
	}

	return nil
}

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

// ScrapeCareerPage fetches and parses job listings from the given URL.
// It detects the ATS platform and applies platform-specific parsing logic,
// falling back to generic extraction. Partial results are returned even when
// some sub-pages fail.
func ScrapeCareerPage(targetURL string) (*ScrapeResult, error) {
	p := detectPlatform(targetURL)
	result := &ScrapeResult{
		SourceURL: targetURL,
		ScrapedAt: time.Now().UTC().Format(time.RFC3339),
		Platform:  string(p),
	}

	client := newHTTPClient()

	doc, err := fetchDocument(client, targetURL)
	if err != nil {
		result.Error = err.Error()
		slog.Error("scraper: failed to fetch page", "url", targetURL, "error", err)
		return result, err
	}

	var jobs []JobListing
	switch p {
	case platformHRMOS:
		jobs = scrapeHRMOS(client, doc, targetURL)
	case platformSNAR:
		jobs = scrapeSNAR(client, doc, targetURL)
	case platformAXOL:
		jobs = scrapeAXOL(client, doc, targetURL)
	case platformLever:
		jobs = scrapeLever(client, doc, targetURL)
	case platformGreenhouse:
		jobs = scrapeGreenhouse(client, doc, targetURL)
	default:
		jobs = scrapeGeneric(client, doc, targetURL)
	}

	result.Jobs = jobs
	if len(jobs) == 0 {
		slog.Info("scraper: no jobs found", "url", targetURL, "platform", string(p))
	}

	return result, nil
}
