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
	platformHRMOS            platform = "hrmos"
	platformSNAR             platform = "snar"
	platformAXOL             platform = "axol"
	platformLever            platform = "lever"
	platformGreenhouse       platform = "greenhouse"
	platformToyotaConnected  platform = "toyotaconnected"
	platformJPosting         platform = "jposting"
	platformDensoCreate      platform = "densocreate"
	platformAisinSoftware    platform = "aisinsoftware"
	platformToyotaKyushu     platform = "toyota-kyushu"
	platformGeneric          platform = "generic"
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
	case strings.Contains(rawURL, "toyotaconnected.co.jp/career"):
		return platformToyotaConnected
	case strings.Contains(rawURL, "toyota-kyushu.com") && strings.Contains(rawURL, "career"):
		return platformToyotaKyushu
	case strings.Contains(rawURL, "jposting.net") || strings.Contains(rawURL, "jcareers.com"):
		return platformJPosting
	case strings.Contains(rawURL, "denso-create.jp/recruit"):
		return platformDensoCreate
	case strings.Contains(rawURL, "aisin-software") && strings.Contains(rawURL, "career"):
		return platformAisinSoftware
	default:
		// Check if the page uses Lever API (e.g., woven.toyota)
		return platformGeneric
	}
}

// leverBoardMappings maps custom domains to Lever board slugs.
var leverBoardMappings = map[string]leverBoardConfig{
	"woven.toyota": {
		board: "woven-by-toyota",
		params: "location=%E6%84%9B%E7%9F%A5%E7%9C%8C%E5%90%8D%E5%8F%A4%E5%B1%8B%E5%B8%82&location=%E6%9D%B1%E4%BA%AC%E9%83%BD%E4%B8%AD%E5%A4%AE%E5%8C%BA&location=%E9%9D%99%E5%B2%A1%E7%9C%8C%E8%A3%BE%E9%87%8E%E5%B8%82",
	},
}

type leverBoardConfig struct {
	board  string
	params string // extra query params
}

// ---------------------------------------------------------------------------
// Shared HTTP helpers
// ---------------------------------------------------------------------------

const (
	maxDetailPages = 300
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

	// Some platforms (e.g. AXOL) return 404 but with valid HTML content.
	if resp.StatusCode >= 500 {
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

var multiTab = regexp.MustCompile(`[\t ]{2,}`)

func cleanText(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	// Collapse runs of tabs/spaces into a single space (preserving newlines)
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(multiTab.ReplaceAllString(line, " "))
	}
	s = strings.Join(lines, "\n")
	s = multiBlank.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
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
		job.Salary = formatSalaryValue(ld.BaseSalary.Value)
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
	// Check if this is a list page with links to individual jobs.
	links := collectJobLinks(doc, pageURL, []string{
		`a[href*="/jobs/"]`,
		`.pg-list-cassette a`,
		`.job-list a`,
		`.JobList a`,
		`.JobList__item a`,
	})
	// Filter out the list page itself and category/filter links
	links = filterHRMOSJobLinks(links, pageURL)
	if len(links) > 0 {
		slog.Info("hrmos: fetching detail pages", "count", len(links))
		return fetchDetailPages(client, links, parseHRMOSDetail)
	}

	// Single detail page.
	return parseHRMOSDetail(doc, pageURL)
}

// filterHRMOSJobLinks keeps only individual job detail URLs.
func filterHRMOSJobLinks(links []string, pageURL string) []string {
	var filtered []string
	seen := make(map[string]bool)
	for _, l := range links {
		// Skip list pages (ends with /jobs or /jobs?...)
		parsed, err := url.Parse(l)
		if err != nil {
			continue
		}
		path := strings.TrimSuffix(parsed.Path, "/")
		// Must be a detail page: /pages/{company}/jobs/{jobId}
		if !strings.Contains(path, "/jobs/") {
			continue
		}
		// Remove query params for dedup
		cleanURL := parsed.Scheme + "://" + parsed.Host + parsed.Path
		if seen[cleanURL] {
			continue
		}
		seen[cleanURL] = true
		filtered = append(filtered, cleanURL)
	}
	if len(filtered) > maxDetailPages {
		filtered = filtered[:maxDetailPages]
	}
	return filtered
}

func parseHRMOSDetail(doc *goquery.Document, pageURL string) []JobListing {
	// Try JSON-LD and split HRMOS description sections.
	if jobs := parseHRMOSJsonLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	job := JobListing{URL: pageURL, RawFields: make(map[string]string)}

	// Title from heading.
	for _, sel := range []string{".sg-corporate-name", ".job-title", ".JobTitle", "h1"} {
		if t := cleanText(doc.Find(sel).First().Text()); t != "" {
			job.Title = t
			break
		}
	}

	// Location from HRMOS description area
	if loc := cleanText(doc.Find(".pg-descriptions-location").First().Text()); loc != "" {
		job.Location = loc
	}

	// Parse markdown sections with h1 headings
	doc.Find(".pg-markdown h1, .jsc-markdown-text h1").Each(func(_ int, h1 *goquery.Selection) {
		heading := cleanText(h1.Text())
		// Collect text of all siblings until next h1
		var parts []string
		h1.NextAll().Each(func(_ int, sib *goquery.Selection) {
			if sib.Is("h1") {
				return
			}
			if t := cleanText(sib.Text()); t != "" {
				parts = append(parts, t)
			}
		})
		content := strings.Join(parts, "\n")
		if content == "" {
			return
		}
		applyHRMOSSection(&job, heading, content)
	})

	// Parse table th/td pairs in HRMOS description sections (e.g., densotechno)
	doc.Find(".pg-descriptions table, .pg-markdown table, .jsc-markdown-text table").Each(func(_ int, tbl *goquery.Selection) {
		tbl.Find("tr").Each(func(_ int, tr *goquery.Selection) {
			th := tr.Find("th").First()
			td := tr.Find("td").First()
			if th.Length() == 0 || td.Length() == 0 {
				return
			}
			label := cleanText(th.Text())
			// Convert <br> and <pre> to newlines for readability
			tdHTML, _ := td.Html()
			tdHTML = strings.ReplaceAll(tdHTML, "<br/>", "\n")
			tdHTML = strings.ReplaceAll(tdHTML, "<br>", "\n")
			tdHTML = strings.ReplaceAll(tdHTML, "<br />", "\n")
			value := cleanText(stripHTML(tdHTML))
			if label == "" || value == "" {
				return
			}
			applyHRMOSTableField(&job, label, value)
		})
	})

	if len(job.RawFields) == 0 {
		job.RawFields = nil
	}
	if job.Title == "" && job.Description == "" {
		return nil
	}
	return []JobListing{job}
}

// parseHRMOSJsonLD parses JSON-LD and splits the description by <h1> headings.
func parseHRMOSJsonLD(doc *goquery.Document, pageURL string) []JobListing {
	var jobs []JobListing
	doc.Find(`script[type="application/ld+json"]`).Each(func(_ int, s *goquery.Selection) {
		raw := s.Text()
		var ld jsonLDJobPosting
		if err := json.Unmarshal([]byte(raw), &ld); err != nil || !isJobPosting(ld.Type) {
			return
		}

		job := jobFromLD(ld, pageURL)

		// Split the HTML description by <h1> tags into sections.
		htmlDesc := ld.Description
		if strings.Contains(htmlDesc, "<h1>") {
			sections := splitHTMLBySections(htmlDesc)
			job.Description = ""
			job.Requirements = ""
			if job.RawFields == nil {
				job.RawFields = make(map[string]string)
			}
			for heading, content := range sections {
				applyHRMOSSection(&job, heading, content)
			}
			if len(job.RawFields) == 0 {
				job.RawFields = nil
			}
		}

		jobs = append(jobs, job)
	})
	return jobs
}

// splitHTMLBySections splits HTML content by <h1>...</h1> headings.
func splitHTMLBySections(htmlContent string) map[string]string {
	re := regexp.MustCompile(`(?i)<h1[^>]*>(.*?)</h1>`)
	indices := re.FindAllStringIndex(htmlContent, -1)
	headings := re.FindAllStringSubmatch(htmlContent, -1)

	sections := make(map[string]string)
	for i, match := range headings {
		heading := cleanText(stripHTML(match[1]))
		if heading == "" {
			continue
		}
		// Content starts after this heading's end, ends at next heading or EOF
		start := indices[i][1]
		end := len(htmlContent)
		if i+1 < len(indices) {
			end = indices[i+1][0]
		}
		content := cleanText(stripHTML(htmlContent[start:end]))
		if content != "" {
			sections[heading] = content
		}
	}
	return sections
}

// applyHRMOSSection maps a heading+content to the appropriate job field.
func applyHRMOSSection(job *JobListing, heading, content string) {
	switch {
	case containsAny(heading, "職務内容", "業務内容", "仕事内容"):
		job.Description = content
	case containsAny(heading, "応募資格", "必須要件", "求める人材"):
		job.Requirements = content
	case containsAny(heading, "待遍", "給与", "年収", "報酬"):
		if job.Salary == "" {
			job.Salary = content
		} else {
			job.RawFields[heading] = content
		}
	case containsAny(heading, "会社情報", "関連URL"):
		// Skip these generic sections
	default:
		if job.RawFields == nil {
			job.RawFields = make(map[string]string)
		}
		job.RawFields[heading] = content
	}
}

// applyHRMOSTableField maps HRMOS table th/td pairs to job fields.
func applyHRMOSTableField(job *JobListing, label, value string) {
	switch {
	case containsAny(label, "応募資格"):
		job.Requirements = appendValue(job.Requirements, value)
	case containsAny(label, "給与"):
		if job.Salary == "" {
			job.Salary = value
		}
	case containsAny(label, "勤務地"):
		if job.Location == "" || job.Location == "地図で確認" {
			job.Location = value
		}
	case containsAny(label, "雇用形態"):
		if job.EmploymentType == "" {
			job.EmploymentType = value
		}
	case containsAny(label, "職種", "募集ポジション"):
		if job.Department == "" {
			job.Department = value
		}
	case containsAny(label, "契約期間", "加入保険", "受動喫煙"):
		// Skip less important fields
	default:
		if job.RawFields == nil {
			job.RawFields = make(map[string]string)
		}
		job.RawFields[label] = value
	}
}

// --- SNAR -----------------------------------------------------------------
//
// SNAR (snar.jp) is a Japanese ATS built on ASP.NET WebForms.
// The job list page uses repeater controls with IDs like:
//   rpt_GroupItem_customBg_{N}  — outer container
//   rpt_GroupItem_lkb_Title_{N} — title link inside <h3 class="tit">
//   <p>                         — job description
//   <dl class="guidelines">     — field pairs (職種, 勤務地, etc.)
//   <ul class="tag"> > <li> > <a> — tag labels
// Detail pages are loaded via __doPostBack (AJAX), so we parse the list page directly.

func scrapeSNAR(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	// Try SNAR repeater-based list first.
	jobs := parseSNARRepeater(doc, pageURL)
	if len(jobs) > 0 {
		// Collect PostBack targets for detail pages
		targets := collectSNARPostBackTargets(doc)
		if len(targets) > 0 {
			// Extract ASP.NET form fields for PostBack
			formFields := extractASPNetFormFields(doc)
			slog.Info("snar: fetching detail pages via PostBack",
				"jobs", len(jobs), "targets", len(targets))
			fetchSNARDetails(client, pageURL, formFields, targets, jobs)
		}
		return jobs
	}

	// JSON-LD fallback.
	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}

	// Generic fallback for non-standard SNAR pages.
	return parseSNARGeneric(client, doc, pageURL)
}

func parseSNARRepeater(doc *goquery.Document, pageURL string) []JobListing {
	var jobs []JobListing

	// Each job item container
	doc.Find(`div[id^="rpt_GroupItem_customBg_"]`).Each(func(i int, block *goquery.Selection) {
		job := JobListing{URL: pageURL, RawFields: make(map[string]string)}

		// Title from h3.tit > a
		job.Title = cleanText(block.Find("h3.tit a").First().Text())
		if job.Title == "" {
			job.Title = cleanText(block.Find("h3.tit").First().Text())
		}
		if job.Title == "" {
			job.Title = cleanText(block.Find("h3").First().Text())
		}

		// Description from <p> inside .contents
		block.Find(".contents > p, div[id*='div_contents'] > p").Each(func(_ int, p *goquery.Selection) {
			text := cleanText(p.Text())
			if text != "" && job.Description == "" {
				job.Description = text
			}
		})

		// Fields from dl.guidelines
		block.Find("dl.guidelines, dl").Each(func(_ int, dl *goquery.Selection) {
			currentLabel := ""
			dl.Children().Each(func(_ int, child *goquery.Selection) {
				if child.Is("dt") {
					currentLabel = cleanText(child.Text())
				} else if child.Is("dd") && currentLabel != "" {
					// SNAR often nests dd inside dd; skip the wrapper dd with class "non-displayPc"
					if child.HasClass("non-displayPc") {
						return
					}
					val := cleanText(child.Text())
					// Remove surrounding brackets [xxx]
					val = strings.TrimPrefix(val, "[")
					val = strings.TrimPrefix(val, "［")
					val = strings.TrimSuffix(val, "]")
					val = strings.TrimSuffix(val, "］")
					if val == "" {
						return
					}

					// Accumulate multiple dd values for same dt
					switch {
					case containsAny(currentLabel, "職種", "カテゴリ"):
						job.Department = appendValue(job.Department, val)
					case containsAny(currentLabel, "勤務地", "就業場所", "勤務場所"):
						job.Location = appendValue(job.Location, val)
					case containsAny(currentLabel, "給与", "年収", "報酬"):
						job.Salary = appendValue(job.Salary, val)
					case containsAny(currentLabel, "雇用形態", "契約"):
						job.EmploymentType = appendValue(job.EmploymentType, val)
					default:
						job.RawFields[currentLabel] = appendValue(job.RawFields[currentLabel], val)
					}
				}
			})
		})

		// Tags from ul.tag > li > a
		var tags []string
		block.Find("ul.tag li a").Each(func(_ int, a *goquery.Selection) {
			tag := cleanText(a.Text())
			if tag != "" {
				tags = append(tags, tag)
			}
		})
		if len(tags) > 0 {
			job.RawFields["タグ"] = strings.Join(tags, ", ")
		}

		// Clean up empty RawFields
		if len(job.RawFields) == 0 {
			job.RawFields = nil
		}

		if job.Title != "" {
			jobs = append(jobs, job)
		}
	})

	return jobs
}

// ---------------------------------------------------------------------------
// SNAR PostBack detail fetching
// ---------------------------------------------------------------------------

// collectSNARPostBackTargets finds all __doPostBack targets for job titles.
func collectSNARPostBackTargets(doc *goquery.Document) []string {
	var targets []string
	// goquery unescapes &#39; to ' so match actual single quotes.
	// Pattern: javascript:__doPostBack('rpt_GroupItem$ctl00$lkb_Title','')
	re := regexp.MustCompile(`__doPostBack\('(rpt_GroupItem\$ctl\d+\$lkb_Title)'`)
	doc.Find("h3.tit a, h3 a").Each(func(_ int, a *goquery.Selection) {
		href, exists := a.Attr("href")
		if !exists {
			return
		}
		matches := re.FindStringSubmatch(href)
		if len(matches) >= 2 {
			targets = append(targets, matches[1])
		}
	})
	return targets
}

// extractASPNetFormFields extracts hidden form fields needed for PostBack.
func extractASPNetFormFields(doc *goquery.Document) map[string]string {
	fields := make(map[string]string)
	doc.Find("input[type=hidden]").Each(func(_ int, s *goquery.Selection) {
		name, _ := s.Attr("name")
		value, _ := s.Attr("value")
		if name != "" {
			fields[name] = value
		}
	})
	return fields
}

// fetchSNARDetails fetches detail pages for each job via PostBack
// and enriches the job listings with 業務内容, 応募資格, etc.
func fetchSNARDetails(
	client *http.Client,
	pageURL string,
	formFields map[string]string,
	targets []string,
	jobs []JobListing,
) {
	if len(targets) != len(jobs) {
		slog.Warn("snar: target/job count mismatch",
			"targets", len(targets), "jobs", len(jobs))
	}

	type detailResult struct {
		index int
		data  snarDetailData
		err   error
	}

	results := make(chan detailResult, len(targets))
	sem := make(chan struct{}, concurrency)

	for i, target := range targets {
		if i >= len(jobs) {
			break
		}
		go func(idx int, eventTarget string) {
			sem <- struct{}{}
			defer func() { <-sem }()

			// Add delay between requests
			if idx > 0 {
				time.Sleep(delayBetween)
			}

			data, err := fetchSNARDetailPage(client, pageURL, formFields, eventTarget)
			results <- detailResult{index: idx, data: data, err: err}
		}(i, target)
	}

	// Collect results
	for range targets {
		if len(results) == 0 && len(targets) > len(jobs) {
			break
		}
		select {
		case r := <-results:
			if r.err != nil {
				slog.Warn("snar: detail fetch failed", "index", r.index, "error", r.err)
				continue
			}
			if r.index < len(jobs) {
				applySNARDetail(&jobs[r.index], r.data)
			}
		case <-time.After(60 * time.Second):
			slog.Warn("snar: timeout waiting for detail results")
			return
		}
	}
}

type snarDetailData struct {
	sections map[string]string // h4 title -> content text
}

func fetchSNARDetailPage(
	client *http.Client,
	pageURL string,
	formFields map[string]string,
	eventTarget string,
) (snarDetailData, error) {
	// Build form data
	formData := url.Values{}
	for k, v := range formFields {
		formData.Set(k, v)
	}
	formData.Set("__EVENTTARGET", eventTarget)
	formData.Set("__EVENTARGUMENT", "")

	req, err := http.NewRequest(http.MethodPost, pageURL, strings.NewReader(formData.Encode()))
	if err != nil {
		return snarDetailData{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Language", "ja,en;q=0.9")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	resp, err := client.Do(req)
	if err != nil {
		return snarDetailData{}, fmt.Errorf("post: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return snarDetailData{}, fmt.Errorf("status %d", resp.StatusCode)
	}

	utfReader, err := charset.NewReader(resp.Body, resp.Header.Get("Content-Type"))
	if err != nil {
		return snarDetailData{}, fmt.Errorf("charset: %w", err)
	}

	doc, err := goquery.NewDocumentFromReader(utfReader)
	if err != nil {
		return snarDetailData{}, fmt.Errorf("parse: %w", err)
	}

	data := snarDetailData{sections: make(map[string]string)}

	// Parse rpt_Custom sections: <div id="rpt_Custom_pnl_Custom_N"> > <h4> + <p>
	doc.Find(`div[id^="rpt_Custom_pnl_Custom_"]`).Each(func(_ int, div *goquery.Selection) {
		title := cleanText(div.Find("h4").First().Text())
		if title == "" {
			return
		}
		// Get all text content after h4, stripping HTML
		content := cleanText(stripHTML(div.Find("h4").First().NextAll().Text()))
		if content == "" {
			// Fallback: get the <p> content
			var parts []string
			div.Find("p").Each(func(_ int, p *goquery.Selection) {
				t := cleanText(p.Text())
				if t != "" {
					parts = append(parts, t)
				}
			})
			content = strings.Join(parts, "\n")
		}
		if content != "" {
			data.sections[title] = content
		}
	})

	return data, nil
}

// applySNARDetail enriches a JobListing with detail data.
func applySNARDetail(job *JobListing, data snarDetailData) {
	if job.RawFields == nil {
		job.RawFields = make(map[string]string)
	}
	for title, content := range data.sections {
		switch {
		case containsAny(title, "業務内容", "仕事内容", "職務内容"):
			job.Description = content
		case containsAny(title, "応募資格", "必須要件", "求める人材"):
			job.Requirements = content
		case containsAny(title, "待遍", "給与", "年収", "報酬"):
			if job.Salary == "" {
				job.Salary = content
			} else {
				job.RawFields[title] = content
			}
		case containsAny(title, "勤務形態", "雇用形態"):
			if job.EmploymentType == "" {
				job.EmploymentType = content
			} else {
				job.RawFields[title] = content
			}
		default:
			job.RawFields[title] = content
		}
	}
	if len(job.RawFields) == 0 {
		job.RawFields = nil
	}
}

// formatSalaryValue extracts a human-readable salary from JSON-LD baseSalary.value.
func formatSalaryValue(v interface{}) string {
	switch val := v.(type) {
	case map[string]interface{}:
		min, _ := val["minValue"]
		max, _ := val["maxValue"]
		unit, _ := val["unitText"]
		var parts []string
		if min != nil && fmt.Sprintf("%v", min) != "0" && fmt.Sprintf("%v", min) != "<nil>" {
			parts = append(parts, fmt.Sprintf("%v", min))
		}
		if max != nil && fmt.Sprintf("%v", max) != "0" && fmt.Sprintf("%v", max) != "<nil>" {
			parts = append(parts, fmt.Sprintf("%v", max))
		}
		result := strings.Join(parts, "〜")
		if u, ok := unit.(string); ok && u != "" {
			switch u {
			case "MONTH":
				result += "円/月"
			case "YEAR":
				result += "円/年"
			case "HOUR":
				result += "円/時"
			default:
				result += " (" + u + ")"
			}
		}
		return result
	case string:
		return val
	default:
		s := fmt.Sprintf("%v", v)
		if s == "<nil>" {
			return ""
		}
		return s
	}
}

// containsAny checks if s contains any of the given substrings.
func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// appendValue joins multiple values with "、".
func appendValue(existing, newVal string) string {
	if existing == "" {
		return newVal
	}
	return existing + "、" + newVal
}

func parseSNARGeneric(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	// DL/table fallback
	jobs := parseDefinitionLists(doc, pageURL)
	if len(jobs) > 0 {
		for i := range jobs {
			if jobs[i].Title == "" {
				jobs[i].Title = extractHeadingTitle(doc)
			}
		}
		return jobs
	}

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
//
// AXOL (axol.jp) job listing pages embed full details inline.
// Structure per job:
//   .job__offer__wrap  — container
//     .jsAxolJob_title  — title
//     .job__offer__detail__item (repeated)
//       .job__offer__detail__title — field label
//       .job__offer__detail__text  — field value
// Pagination: ?page=N in URL

func scrapeAXOL(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	// Try the AXOL inline list parser first.
	jobs := parseAXOLInline(doc, pageURL)

	// Handle pagination: fetch subsequent pages.
	if len(jobs) > 0 {
		for page := 2; page <= 30; page++ {
			nextURL := buildAXOLPageURL(pageURL, page)
			time.Sleep(delayBetween)
			nextDoc, err := fetchDocument(client, nextURL)
			if err != nil {
				slog.Warn("axol: pagination fetch failed", "page", page, "error", err)
				break
			}
			pageJobs := parseAXOLInline(nextDoc, pageURL)
			if len(pageJobs) == 0 {
				break
			}
			// Detect duplicate page (AXOL returns last page for out-of-range)
			if pageJobs[0].Title == jobs[len(jobs)-1].Title ||
				pageJobs[0].Title == jobs[0].Title {
				break
			}
			jobs = append(jobs, pageJobs...)
			// Check if this page had pagination link to next
			hasNext := false
			nextDoc.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
				href, _ := a.Attr("href")
				if strings.Contains(href, fmt.Sprintf("page=%d", page+1)) {
					hasNext = true
				}
			})
			if !hasNext {
				break
			}
		}
		slog.Info("axol: total jobs scraped", "count", len(jobs))
		return jobs
	}

	// Fallback: JSON-LD / generic
	if jobs := parseJSONLD(doc, pageURL); len(jobs) > 0 {
		return jobs
	}
	jobs = parseTableRows(doc, pageURL)
	if len(jobs) == 0 {
		jobs = parseDefinitionLists(doc, pageURL)
	}
	return jobs
}

func buildAXOLPageURL(baseURL string, page int) string {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return baseURL
	}
	q := parsed.Query()
	q.Set("page", fmt.Sprintf("%d", page))
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

func parseAXOLInline(doc *goquery.Document, pageURL string) []JobListing {
	var jobs []JobListing

	doc.Find(".job__offer__box__wrap").Each(func(_ int, block *goquery.Selection) {
		job := JobListing{URL: pageURL, RawFields: make(map[string]string)}

		// Title
		job.Title = cleanText(block.Find(".jsAxolJob_title").First().Text())
		if job.Title == "" {
			job.Title = cleanText(block.Find(".job__offer__title__text").First().Text())
		}

		// Detail fields
		block.Find(".job__offer__detail__item").Each(func(_ int, item *goquery.Selection) {
			label := cleanText(item.Find(".job__offer__detail__title").First().Text())
			// Get HTML content and strip tags for value
			valueHTML, _ := item.Find(".job__offer__detail__text").First().Html()
			value := cleanText(stripHTML(valueHTML))
			if label == "" || value == "" {
				return
			}

			switch {
			case containsAny(label, "仕事の内容（概要", "業務内容", "職務内容", "仕事内容"):
				job.Description = appendValue(job.Description, value)
			case containsAny(label, "必要スキル", "応募資格", "必須", "歓迎", "優遍"):
				job.Requirements = appendValue(job.Requirements, "["+label+"] "+value)
			case containsAny(label, "勤務地", "就業場所"):
				job.Location = appendValue(job.Location, value)
			case containsAny(label, "雇用形態"):
				job.EmploymentType = value
			case label == "配属先　部署" || label == "配属先部署" || label == "部署" || label == "部門":
				job.Department = appendValue(job.Department, value)
			case containsAny(label, "想定年収", "月給", "給与", "年収"):
				job.Salary = appendValue(job.Salary, "["+label+"] "+value)
			case containsAny(label, "求人カテゴリー"):
				if job.Department == "" {
					job.Department = value
				} else {
					job.RawFields[label] = value
				}
			default:
				job.RawFields[label] = value
			}
		})

		if len(job.RawFields) == 0 {
			job.RawFields = nil
		}
		if job.Title != "" {
			jobs = append(jobs, job)
		}
	})

	return jobs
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

// fetchLeverAPI fetches jobs from the Lever public API.
func fetchLeverAPI(client *http.Client, board, extraParams, pageURL string) []JobListing {
	apiURL := fmt.Sprintf("https://api.lever.co/v0/postings/%s?mode=json", board)
	if extraParams != "" {
		apiURL += "&" + extraParams
	}

	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		slog.Warn("lever api: build request", "error", err)
		return nil
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		slog.Warn("lever api: fetch", "error", err)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		slog.Warn("lever api: status", "status", resp.StatusCode)
		return nil
	}

	var postings []leverPosting
	if err := json.NewDecoder(resp.Body).Decode(&postings); err != nil {
		slog.Warn("lever api: decode", "error", err)
		return nil
	}

	var jobs []JobListing
	for _, p := range postings {
		job := JobListing{
			Title:          cleanText(p.Text),
			Description:    cleanText(stripHTML(p.DescriptionPlain)),
			Location:       p.Categories.Location,
			Department:     p.Categories.Team,
			EmploymentType: p.Categories.Commitment,
			URL:            p.HostedURL,
			RawFields:      make(map[string]string),
		}

		// Parse structured lists (業務内容, 必須条件, 歓迎条件, etc.)
		for _, list := range p.Lists {
			listTitle := cleanText(list.Text)
			listContent := cleanText(stripHTML(list.Content))
			if listContent == "" {
				continue
			}
			switch {
			case containsAny(listTitle, "業務内容", "仕事内容", "職務内容", "Responsibilities", "What you"):
				job.Description = listContent
			case containsAny(listTitle, "必須", "応募資格", "Requirements", "Must", "Minimum"):
				job.Requirements = appendValue(job.Requirements, "[" + listTitle + "] " + listContent)
			case containsAny(listTitle, "歓迎", "Nice", "Preferred", "Want", "Plus"):
				job.Requirements = appendValue(job.Requirements, "[" + listTitle + "] " + listContent)
			default:
				job.RawFields[listTitle] = listContent
			}
		}

		// Additional info
		if p.AdditionalPlain != "" {
			job.RawFields["その他"] = cleanText(stripHTML(p.AdditionalPlain))
		}

		if len(job.RawFields) == 0 {
			job.RawFields = nil
		}
		jobs = append(jobs, job)
	}

	slog.Info("lever api: fetched jobs", "count", len(jobs), "board", board)
	return jobs
}

type leverPosting struct {
	Text               string `json:"text"`
	Description        string `json:"description"`
	DescriptionPlain   string `json:"descriptionPlain"`
	AdditionalPlain    string `json:"additionalPlain"`
	HostedURL          string `json:"hostedUrl"`
	Categories         struct {
		Commitment string `json:"commitment"`
		Department string `json:"department"`
		Location   string `json:"location"`
		Team       string `json:"team"`
	} `json:"categories"`
	Lists []struct {
		Text    string `json:"text"`
		Content string `json:"content"`
	} `json:"lists"`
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

// ---------------------------------------------------------------------------
// Toyota Connected (company.toyotaconnected.co.jp/career/)
// ---------------------------------------------------------------------------

func scrapeToyotaConnected(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	// Collect all detail.php?id=XXX links from the career top page
	baseURL, _ := url.Parse(pageURL)
	seen := map[string]bool{}
	var detailURLs []string
	doc.Find(`a[href*="detail.php"]`).Each(func(_ int, a *goquery.Selection) {
		href, exists := a.Attr("href")
		if !exists {
			return
		}
		absURL := resolveURL(baseURL.String(), href)
		if !seen[absURL] {
			seen[absURL] = true
			detailURLs = append(detailURLs, absURL)
		}
	})
	slog.Info("toyotaconnected: found detail links", "count", len(detailURLs))
	if len(detailURLs) == 0 {
		return nil
	}
	return fetchDetailPages(client, detailURLs, parseToyotaConnectedDetail)
}

func parseToyotaConnectedDetail(doc *goquery.Document, pageURL string) []JobListing {
	// Title: h1 text (strip the span category prefix)
	h1 := doc.Find("main.detail h1, main h1").First()
	title := ""
	if h1.Length() > 0 {
		// Remove the span (category label like "IT系に関する募集職種")
		h1copy := h1.Clone()
		h1copy.Find("span").Remove()
		title = cleanText(h1copy.Text())
	}
	if title == "" {
		return nil
	}

	// Category/department from .category div
	category := cleanText(doc.Find(".category").First().Text())

	job := JobListing{
		Title:      title,
		Department: category,
		URL:        pageURL,
		RawFields:  map[string]string{},
	}

	// Parse dl > dt/dd pairs in section.terms
	doc.Find("section.terms dl dt").Each(func(_ int, dt *goquery.Selection) {
		dd := dt.Next()
		if dd.Length() == 0 || goquery.NodeName(dd) != "dd" {
			return
		}
		// Get HTML content and convert br to newlines
		ddHTML, _ := dd.Html()
		ddHTML = strings.ReplaceAll(ddHTML, "<br/>", "\n")
		ddHTML = strings.ReplaceAll(ddHTML, "<br>", "\n")
		ddHTML = strings.ReplaceAll(ddHTML, "<br />", "\n")
		value := cleanText(stripHTML(ddHTML))

		label := cleanText(dt.Text())
		// Remove leading ■ and whitespace
		label = strings.TrimLeft(label, "■\u3000 \t")
		label = strings.TrimSpace(label)

		applyToyotaConnectedField(&job, label, value)
	})

	return []JobListing{job}
}

func applyToyotaConnectedField(job *JobListing, label, value string) {
	switch {
	case containsAny(label, "役割", "業務内容", "仕事内容"):
		job.Description = appendValue(job.Description, value)
	case containsAny(label, "求める経験", "必須", "MUST", "求めるスキル"):
		job.Requirements = appendValue(job.Requirements, "【必須】\n"+value)
	case containsAny(label, "あれば望ましい", "歓迎", "WANT"):
		job.Requirements = appendValue(job.Requirements, "【歓迎】\n"+value)
	case containsAny(label, "求める人物像"):
		job.Requirements = appendValue(job.Requirements, "【求める人物像】\n"+value)
	case containsAny(label, "勤務地", "就業場所"):
		job.Location = value
	case containsAny(label, "給与", "年収", "報酬"):
		job.Salary = value
	case containsAny(label, "雇用形態", "契約"):
		job.EmploymentType = value
	case containsAny(label, "選考部署", "部署", "配属"):
		job.Department = appendValue(job.Department, value)
	case containsAny(label, "等級"):
		job.RawFields[label] = value
	case containsAny(label, "魅力", "ポジション"):
		job.RawFields["ポジションの魅力"] = value
	case containsAny(label, "参考"):
		job.RawFields["参考情報"] = value
	case containsAny(label, "諸条件"):
		// Skip - this links to the common info section
	default:
		if value != "" {
			job.RawFields[label] = value
		}
	}
}

// ---------------------------------------------------------------------------
// ---------------------------------------------------------------------------
// Toyota Kyushu (toyota-kyushu.com/recruit/careers.html)
// Single page: h4 = job title, followed by table with 3 rows
// (主な業務内容 / 必要資格・経験 / 勤務地)
// h3 = category (事務系・技術系 / 技能系)
// ---------------------------------------------------------------------------

func scrapeToyotaKyushu(doc *goquery.Document, pageURL string) []JobListing {
	var jobs []JobListing
	currentCategory := ""
	waitingForTable := false // true after h4 is seen, before its table

	// Iterate over h3, h4, and table elements in document order
	doc.Find("h3, h4, table").Each(func(_ int, el *goquery.Selection) {
		switch goquery.NodeName(el) {
		case "h3":
			text := cleanText(el.Text())
			if containsAny(text, "募集業務", "募集職種") {
				currentCategory = text
			}
			waitingForTable = false
		case "h4":
			title := cleanText(el.Text())
			if title == "" {
				return
			}
			job := JobListing{
				Title:      title,
				Department: currentCategory,
				URL:        pageURL,
			}
			jobs = append(jobs, job)
			waitingForTable = true
		case "table":
			if !waitingForTable || len(jobs) == 0 {
				return
			}
			waitingForTable = false
			job := &jobs[len(jobs)-1]
			el.Find("tr").Each(func(_ int, tr *goquery.Selection) {
				th := tr.Find("th").First()
				td := tr.Find("td").First()
				if th.Length() == 0 || td.Length() == 0 {
					return
				}
				label := cleanText(th.Text())
				tdHTML, _ := td.Html()
				tdHTML = strings.ReplaceAll(tdHTML, "<br/>", "\n")
				tdHTML = strings.ReplaceAll(tdHTML, "<br>", "\n")
				tdHTML = strings.ReplaceAll(tdHTML, "<br />", "\n")
				value := cleanText(stripHTML(tdHTML))

				switch {
				case containsAny(label, "業務内容"):
					job.Description = value
				case containsAny(label, "資格", "経験", "応募"):
					job.Requirements = value
				case containsAny(label, "勤務地"):
					job.Location = value
				default:
					if job.RawFields == nil {
						job.RawFields = make(map[string]string)
					}
					job.RawFields[label] = value
				}
			})
		}
	})

	slog.Info("toyota-kyushu: parsed jobs", "count", len(jobs))
	return jobs
}

// ---------------------------------------------------------------------------
// JPosting (jsd.jposting.net) — Toyota Systems, Daihatsu, etc.
// ---------------------------------------------------------------------------

// jpostingBoardConfig holds the API host info for a jposting board.
type jpostingBoardConfig struct {
	board   string // e.g. "toyotasystems", "daihatsu"
	listURL string // jobs list API URL
	detURL  string // job detail base URL
}

func parseJPostingBoard(rawURL string) jpostingBoardConfig {
	// Extract board name from URL like https://jsd.jposting.net/toyotasystems/
	u, _ := url.Parse(rawURL)
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	board := parts[0]
	return jpostingBoardConfig{
		board:   board,
		listURL: fmt.Sprintf("https://jsdp03.jcareers.com/%s/u/jobs.phtml?job_list=1", board),
		detURL:  fmt.Sprintf("https://js03.jposting.net/%s/u/job.phtml", board),
	}
}

func scrapeJPosting(client *http.Client, pageURL string) []JobListing {
	// SSR variant: js03.jposting.net with direct HTML job list
	if strings.Contains(pageURL, "js03.jposting.net") {
		return scrapeJPostingSSR(client, pageURL)
	}

	cfg := parseJPostingBoard(pageURL)
	slog.Info("jposting: fetching job list", "board", cfg.board)

	// Fetch job list JSON
	req, err := http.NewRequest("GET", cfg.listURL, nil)
	if err != nil {
		slog.Error("jposting: request error", "error", err)
		return nil
	}
	req.Header.Set("Referer", pageURL)
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		slog.Error("jposting: fetch error", "error", err)
		return nil
	}
	defer resp.Body.Close()

	var data jpostingJobList
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		slog.Error("jposting: json decode error", "error", err)
		return nil
	}

	// Collect all job IDs with category
	type jobRef struct {
		id       string
		name     string
		category string
		tags     map[string]string
	}
	var refs []jobRef
	for _, cat := range data.Embedded.JobCategory {
		for _, job := range cat.Embedded.Job {
			refs = append(refs, jobRef{
				id:       job.ID,
				name:     job.Name,
				category: cat.Name,
				tags:     job.JobTags,
			})
		}
	}
	slog.Info("jposting: found jobs in list", "count", len(refs))

	// Fetch detail pages concurrently
	var (
		mu   sync.Mutex
		jobs []JobListing
		sem  = make(chan struct{}, concurrency)
		wg   sync.WaitGroup
	)
	for _, ref := range refs {
		wg.Add(1)
		sem <- struct{}{}
		go func(r jobRef) {
			defer wg.Done()
			defer func() { <-sem }()
			time.Sleep(delayBetween)

			detailURL := fmt.Sprintf("%s?job_code=%s", cfg.detURL, r.id)
			job := fetchJPostingDetail(client, detailURL, pageURL)
			if job == nil {
				// Fallback: use list data
				job = &JobListing{Title: r.name, URL: detailURL}
			}
			if job.Title == "" {
				job.Title = r.name
			}
			if job.Department == "" {
				job.Department = r.category
			}
			if job.URL == "" {
				job.URL = detailURL
			}
			// Add tags to raw fields
			if len(r.tags) > 0 {
				if job.RawFields == nil {
					job.RawFields = make(map[string]string)
				}
				var tagVals []string
				for _, v := range r.tags {
					tagVals = append(tagVals, v)
				}
				job.RawFields["タグ"] = strings.Join(tagVals, ", ")
			}

			mu.Lock()
			jobs = append(jobs, *job)
			mu.Unlock()
		}(ref)
	}
	wg.Wait()
	return jobs
}

func fetchJPostingDetail(client *http.Client, detailURL, referer string) *JobListing {
	req, err := http.NewRequest("GET", detailURL, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Referer", referer)
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		slog.Error("jposting: detail fetch error", "url", detailURL, "error", err)
		return nil
	}
	defer resp.Body.Close()

	// EUC-JP encoded pages — use charset detection
	reader, err := charset.NewReader(resp.Body, resp.Header.Get("Content-Type"))
	if err != nil {
		return nil
	}
	doc, err := goquery.NewDocumentFromReader(reader)
	if err != nil {
		return nil
	}

	return parseJPostingDetailPage(doc, detailURL)
}

func parseJPostingDetailPage(doc *goquery.Document, pageURL string) *JobListing {
	// Title: h4 is job title, h3 is category
	title := cleanText(doc.Find("h4").First().Text())
	if title == "" {
		title = cleanText(doc.Find(".jobbox h3").Last().Text())
	}
	if title == "" {
		title = cleanText(doc.Find("title").Text())
		if idx := strings.Index(title, " | "); idx > 0 {
			title = title[:idx]
		}
	}

	job := &JobListing{Title: title, URL: pageURL, RawFields: make(map[string]string)}

	// jposting uses td pairs (odd=label, even=value) without th elements.
	// Each pair: <td>label</td> <td>value</td>
	tds := doc.Find(".jobtable td")
	for i := 0; i+1 < tds.Length(); i += 2 {
		labelTD := tds.Eq(i)
		valueTD := tds.Eq(i + 1)
		label := cleanText(labelTD.Text())
		// Convert br to newlines
		valHTML, _ := valueTD.Html()
		valHTML = strings.ReplaceAll(valHTML, "<br/>", "\n")
		valHTML = strings.ReplaceAll(valHTML, "<br>", "\n")
		valHTML = strings.ReplaceAll(valHTML, "<br />", "\n")
		value := cleanText(stripHTML(valHTML))
		if label != "" && value != "" {
			applyJPostingField(job, label, value)
		}
	}

	if len(job.RawFields) == 0 {
		job.RawFields = nil
	}
	return job
}

func applyJPostingField(job *JobListing, label, value string) {
	switch {
	case containsAny(label, "職務内容", "仕事内容", "業務内容"):
		job.Description = appendValue(job.Description, value)
	case containsAny(label, "応募資格", "必須", "求める"):
		job.Requirements = appendValue(job.Requirements, value)
	case containsAny(label, "勤務地"):
		job.Location = value
	case containsAny(label, "待遇"):
		// Parse salary from 待遇 field
		job.Salary = value
	default:
		if value != "" {
			if job.RawFields == nil {
				job.RawFields = make(map[string]string)
			}
			job.RawFields[label] = value
		}
	}
}

// scrapeJPostingSSR handles the server-side rendered jposting pages
// (js03.jposting.net) where the job list is static HTML with links to detail pages.
func scrapeJPostingSSR(client *http.Client, pageURL string) []JobListing {
	// Fetch the list page (EUC-JP)
	req, err := http.NewRequest("GET", pageURL, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		slog.Error("jposting-ssr: fetch error", "error", err)
		return nil
	}
	defer resp.Body.Close()

	reader, err := charset.NewReader(resp.Body, resp.Header.Get("Content-Type"))
	if err != nil {
		return nil
	}
	doc, err := goquery.NewDocumentFromReader(reader)
	if err != nil {
		return nil
	}

	// Collect job detail links: ?job_code=NNN
	baseURL, _ := url.Parse(pageURL)
	seen := map[string]bool{}
	var detailURLs []string

	// Track category from h3 headings
	categories := map[string]string{} // detailURL -> category
	currentCategory := ""

	doc.Find("h3, a[href*='job_code']").Each(func(_ int, el *goquery.Selection) {
		if goquery.NodeName(el) == "h3" {
			currentCategory = cleanText(el.Text())
			return
		}
		href, exists := el.Attr("href")
		if !exists {
			return
		}
		absURL := resolveURL(baseURL.String(), href)
		if !seen[absURL] {
			seen[absURL] = true
			detailURLs = append(detailURLs, absURL)
			categories[absURL] = currentCategory
		}
	})

	slog.Info("jposting-ssr: found job links", "count", len(detailURLs))
	if len(detailURLs) == 0 {
		return nil
	}

	// Fetch detail pages concurrently
	var (
		mu   sync.Mutex
		jobs []JobListing
		sem  = make(chan struct{}, concurrency)
		wg   sync.WaitGroup
	)
	for _, dURL := range detailURLs {
		wg.Add(1)
		sem <- struct{}{}
		go func(u string) {
			defer wg.Done()
			defer func() { <-sem }()
			time.Sleep(delayBetween)

			job := fetchJPostingDetail(client, u, pageURL)
			if job == nil {
				return
			}
			if job.Department == "" {
				job.Department = categories[u]
			}
			mu.Lock()
			jobs = append(jobs, *job)
			mu.Unlock()
		}(dURL)
	}
	wg.Wait()
	return jobs
}

// jposting JSON structures
type jpostingJobList struct {
	Embedded struct {
		JobCategory map[string]jpostingCategory `json:"job_category"`
	} `json:"_embedded"`
}

type jpostingCategory struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Embedded struct {
		Job map[string]jpostingJob `json:"job"`
	} `json:"_embedded"`
}

type jpostingJob struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	IsNew   bool              `json:"is_new"`
	JobTags map[string]string `json:"job_tags"`
}

// ---------------------------------------------------------------------------
// Denso Create (denso-create.jp/recruit/application-career/)
// ---------------------------------------------------------------------------

func scrapeDensoCreate(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	var jobs []JobListing

	// Table 0 is common info (location, hours, salary, benefits)
	// Tables 1-6 are individual job postings with 募集職種/職務内容/応募要項
	var commonFields map[string]string

	doc.Find("table").Each(func(i int, tbl *goquery.Selection) {
		fields := make(map[string]string)
		tbl.Find("tr").Each(func(_ int, tr *goquery.Selection) {
			th := tr.Find("th").First()
			td := tr.Find("td").First()
			if th.Length() == 0 || td.Length() == 0 {
				return
			}
			label := cleanText(th.Text())
			html, _ := td.Html()
			html = strings.ReplaceAll(html, "<br/>", "\n")
			html = strings.ReplaceAll(html, "<br>", "\n")
			html = strings.ReplaceAll(html, "<br />", "\n")
			value := cleanText(stripHTML(html))
			fields[label] = value
		})

		// First table (i==0) has common info like 勤務地, 給与, etc.
		if i == 0 {
			commonFields = fields
			return
		}

		// Job tables have 募集職種, 職務内容, 応募要項
		title := fields["募集職種"]
		if title == "" {
			return
		}

		job := JobListing{
			Title:        title,
			Description:  fields["職務内容"],
			Requirements: fields["応募要項"],
			URL:          fmt.Sprintf("%s#rec%02d", pageURL, i),
			RawFields:    make(map[string]string),
		}

		// Apply common fields
		if commonFields != nil {
			if v, ok := commonFields["勤務地"]; ok {
				job.Location = v
			}
			if v, ok := commonFields["給与"]; ok {
				job.Salary = v
			}
			for _, key := range []string{"勤務時間", "待遇・福利厚生", "休日・休暇"} {
				if v, ok := commonFields[key]; ok {
					job.RawFields[key] = v
				}
			}
		}
		if len(job.RawFields) == 0 {
			job.RawFields = nil
		}
		jobs = append(jobs, job)
	})

	slog.Info("densocreate: parsed jobs", "count", len(jobs))
	return jobs
}

// ---------------------------------------------------------------------------
// Aisin Software (aisin.com/.../aisin-software/.../career.html)
// ---------------------------------------------------------------------------

func scrapeAisinSoftware(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	var jobs []JobListing

	// Common info from the main table
	commonFields := make(map[string]string)
	doc.Find("table.table01 tr, table.tableStyle01 tr").Each(func(_ int, tr *goquery.Selection) {
		th := tr.Find("th").First()
		td := tr.Find("td").First()
		if th.Length() == 0 || td.Length() == 0 {
			return
		}
		label := cleanText(th.Text())
		// Skip the "オファーポジション" cell which contains all accordions
		if containsAny(label, "オファーポジション") {
			return
		}
		html, _ := td.Html()
		html = strings.ReplaceAll(html, "<br/>", "\n")
		html = strings.ReplaceAll(html, "<br>", "\n")
		html = strings.ReplaceAll(html, "<br />", "\n")
		value := cleanText(stripHTML(html))
		commonFields[label] = value
	})

	// Track current department from h3 headings with ■...部 pattern.
	// Department h3s appear outside dl.accordionVox, while section h3s
	// (■仕事内容, ■応募資格, ■勤務地) appear inside.
	// We iterate over all top-level h3 and dl.accordionVox elements.
	currentDept := ""

	// Collect department h3 elements that are NOT inside dl.accordionVox
	doc.Find("h3").Each(func(_ int, h3 *goquery.Selection) {
		// Skip h3 inside dl.accordionVox (section headings like ■仕事内容)
		if h3.ParentsFiltered("dl.accordionVox").Length() > 0 {
			return
		}
		text := cleanText(h3.Text())
		// Extract ■...部 pattern (may follow other text on same line)
		if idx := strings.Index(text, "■"); idx >= 0 {
			suffix := text[idx:]
			if strings.Contains(suffix, "部") {
				// Extract just the ■...部 portion
				lines := strings.Split(suffix, "\n")
				for _, line := range lines {
					line = strings.TrimSpace(line)
					if strings.HasPrefix(line, "■") && strings.Contains(line, "部") {
						currentDept = strings.TrimPrefix(line, "■")
						break
					}
				}
			}
		}
	})

	// Reset for iteration
	currentDept = ""

	// Use siblings approach: iterate all children of the accordion container
	doc.Find("h3, dl.accordionVox").Each(func(_ int, el *goquery.Selection) {
		if goquery.NodeName(el) == "h3" {
			// Only process h3 outside of accordions
			if el.ParentsFiltered("dl.accordionVox").Length() > 0 {
				return
			}
			text := cleanText(el.Text())
			if idx := strings.Index(text, "■"); idx >= 0 {
				lines := strings.Split(text[idx:], "\n")
				for _, line := range lines {
					line = strings.TrimSpace(line)
					if strings.HasPrefix(line, "■") && strings.Contains(line, "部") {
						currentDept = strings.TrimPrefix(line, "■")
						break
					}
				}
			}
			return
		}

		// dl.accordionVox
		dt := el.Find("dt").First()
		dd := el.Find("dd").First()
		if dt.Length() == 0 || dd.Length() == 0 {
			return
		}

		title := cleanText(dt.Text())
		if title == "" {
			return
		}

		job := JobListing{
			Title:      title,
			Department: currentDept,
			URL:        pageURL,
			RawFields:  make(map[string]string),
		}

		// Parse sections from h3/h4 within dd
		var currentSection string
		var sectionParts []string

		flushSection := func() {
			if currentSection == "" || len(sectionParts) == 0 {
				return
			}
			content := strings.Join(sectionParts, "\n")
			applyAisinSoftwareSection(&job, currentSection, content)
			sectionParts = nil
		}

		dd.Children().Each(func(_ int, child *goquery.Selection) {
			node := goquery.NodeName(child)
			text := cleanText(child.Text())
			if (node == "h3" || node == "h4") && text != "" {
				flushSection()
				currentSection = text
			} else if text != "" {
				sectionParts = append(sectionParts, text)
			}
		})
		flushSection()

		// Apply common fields
		if v, ok := commonFields["給与（モデル年収）"]; ok {
			job.Salary = v
		}
		if v, ok := commonFields["雇用形態"]; ok {
			job.EmploymentType = v
		}
		for _, key := range []string{"諸手当", "賞与", "休日休暇", "福利厚生制度", "勤務時間"} {
			if v, ok := commonFields[key]; ok {
				job.RawFields[key] = v
			}
		}

		if len(job.RawFields) == 0 {
			job.RawFields = nil
		}
		jobs = append(jobs, job)
	})

	slog.Info("aisinsoftware: parsed jobs", "count", len(jobs))
	return jobs
}

func applyAisinSoftwareSection(job *JobListing, heading, content string) {
	switch {
	case containsAny(heading, "■仕事内容", "仕事内容"):
		job.Description = appendValue(job.Description, content)
	case containsAny(heading, "募集背景"):
		job.Description = appendValue(job.Description, "【募集背景】\n"+content)
	case containsAny(heading, "【仕事内容】", "【業務詳細】"):
		job.Description = appendValue(job.Description, content)
	case containsAny(heading, "配属先情報", "ミッション", "方向性"):
		if job.RawFields == nil {
			job.RawFields = make(map[string]string)
		}
		job.RawFields[heading] = content
	case containsAny(heading, "特徴", "やりがい"):
		if job.RawFields == nil {
			job.RawFields = make(map[string]string)
		}
		job.RawFields[heading] = content
	case containsAny(heading, "■応募資格", "応募資格"):
		job.Requirements = appendValue(job.Requirements, content)
	case containsAny(heading, "必須", "MUST"):
		job.Requirements = appendValue(job.Requirements, "【必須(MUST)】\n"+content)
	case containsAny(heading, "歓迎", "WANT"):
		job.Requirements = appendValue(job.Requirements, "【歓迎(WANT)】\n"+content)
	case containsAny(heading, "求める人物像"):
		job.Requirements = appendValue(job.Requirements, "【求める人物像】\n"+content)
	case containsAny(heading, "■勤務地", "勤務地"):
		// Clean up UI artifacts like "閉じる" button text
		content = strings.ReplaceAll(content, "閉じる", "")
		job.Location = strings.TrimSpace(content)
	default:
		if content != "" {
			if job.RawFields == nil {
				job.RawFields = make(map[string]string)
			}
			job.RawFields[heading] = content
		}
	}
}

func scrapeGeneric(client *http.Client, doc *goquery.Document, pageURL string) []JobListing {
	// 0. Check if this domain maps to a known Lever board
	if parsed, err := url.Parse(pageURL); err == nil {
		if cfg, ok := leverBoardMappings[parsed.Host]; ok {
			if jobs := fetchLeverAPI(client, cfg.board, cfg.params, pageURL); len(jobs) > 0 {
				return jobs
			}
		}
	}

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
	case platformToyotaConnected:
		jobs = scrapeToyotaConnected(client, doc, targetURL)
	case platformToyotaKyushu:
		jobs = scrapeToyotaKyushu(doc, targetURL)
	case platformJPosting:
		jobs = scrapeJPosting(client, targetURL)
	case platformDensoCreate:
		jobs = scrapeDensoCreate(client, doc, targetURL)
	case platformAisinSoftware:
		jobs = scrapeAisinSoftware(client, doc, targetURL)
	default:
		jobs = scrapeGeneric(client, doc, targetURL)
	}

	result.Jobs = jobs
	if len(jobs) == 0 {
		slog.Info("scraper: no jobs found", "url", targetURL, "platform", string(p))
	}

	return result, nil
}
