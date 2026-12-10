// Command racewall serves a dashboard whose main page displays cards fed
// by the Go backend over Server-Sent Events, using Datastar on the client.
package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/starfederation/datastar-go/datastar"
)

//go:embed web
var webFS embed.FS

var (
	// Each page is parsed with the shared layout in its own template set, so
	// the page's "content" and "body-attrs" definitions do not collide.
	indexTmpl   = template.Must(template.ParseFS(webFS, "web/layout.html", "web/index.html"))
	driversTmpl = template.Must(template.ParseFS(webFS, "web/layout.html", "web/drivers.html", "web/partials.html"))

	// partialsTmpl is used for the fragments streamed to the dashboard and the
	// driver detail pane.
	partialsTmpl = template.Must(template.ParseFS(webFS, "web/partials.html"))

	// The years dropdown follows the same fragment pattern as the cards: the
	// backend renders <option> markup and Datastar patches it into #year.
	yearOptionTmplStr = `<option value="{{.Year}}"{{if .Selected}} selected{{end}}>{{.Year}}</option>`
	yearOptionTmpl    = template.Must(template.New("yearOption").Parse(yearOptionTmplStr))

	errSessionNotFound = errors.New("session not found")

	// OpenF1 rate-limits clients, so successful responses are cached briefly.
	// Sessions and driver line-ups change rarely within one page visit.
	openF1CacheTTL = 2 * time.Minute

	sessionCacheMu sync.Mutex
	sessionCache   = map[string]cachedSession{}

	driversCacheMu sync.Mutex
	driversCache   = map[string]cachedDrivers{}
)

type cachedSession struct {
	value   raceSession
	expires time.Time
}

type cachedDrivers struct {
	value   []drivers
	expires time.Time
}

// defaultYear is used until the client sends a selectedYear signal.
const defaultYear = "2026"

// card is one piece of data shown on the main page.
// Replace this with whatever your backend actually produces.
type card struct {
	Title      string
	Type       string
	Flag       string
	Location   string
	MeetingKey int
}

// metric is a sample backing value with jitter applied each tick.
type metric struct {
	title   string
	unit    string
	detail  string
	current float64
	min     float64
	max     float64
	warnAt  float64
	critAt  float64
	format  string
}

type raceSession struct {
	CircuitShortName string `json:"circuit_short_name"`
	Location         string `json:"location"`
	Year             int    `json:"year"`
	SessionKey       int    `json:"session_key"`
	SessionType      string `json:"session_type"`
}
type meetings struct {
	MeetingKey       int    `json:"meeting_key"`
	MeetingName      string `json:"meeting_name"`
	Location         string `json:"location"`
	CountryKey       int    `json:"country_key"`
	CountryName      string `json:"country_name"`
	CountryFlag      string `json:"country_flag"`
	CircuitKey       int    `json:"circuit_key"`
	CircuitShortName string `json:"circuit_short_name"`
	CircuitType      string `json:"circuit_type"`
	CircuitImage     string `json:"circuit_image"`
	DateStart        string `json:"date_start"`
	DateEnd          string `json:"date_end"`
	GmtOffset        string `json:"gmt_offset"`
	Year             int    `json:"year"`
}

type drivers struct {
	SessionKey    int    `json:"session_key"`
	DriverNumber  int    `json:"driver_number"`
	BroadcastName string `json:"broadcast_name"`
	Name_Acronym  string `json:"name_acronym"`
	TeamName      string `json:"team_name"`
	TeamColour    string `json:"team_colour"`
	FirstName     string `json:"first_name"`
	LastName      string `json:"last_name"`
	AvatarURL     string `json:"headshot_url"`
}

// yearOption is a single <option> in the seasons dropdown.
type yearOption struct {
	Year     int
	Selected bool
}

// yearSignal is sent by Datastar on every GET to /api/years and
// /api/cards/stream.
type yearSignal struct {
	SelectedYear string `json:"selectedYear"`
}

// pageMeta is the data shared by every page layout.
type pageMeta struct {
	Title string
}

// driversPage backs both /sessions/{sessionKey} and
// /sessions/{sessionKey}/drivers/{driverNumber}. The same template is used for
// the list and the selected-driver variants.
type driversPage struct {
	Title    string
	Session  raceSession
	Drivers  []driverView
	Selected *driverView
}

// driverView is the display model used by the driver templates. Keeping the
// template-facing fields separate from the OpenF1 response makes it easy to add
// computed values and real stats later.
type driverView struct {
	DriverNumber int
	NameAcronym  string
	FullName     string
	TeamName     string
	TeamColour   string
	AvatarURL    string
	Href         string
	DetailURL    string
	Stats        []driverStat
}

type driverStat struct {
	Label string
	Value string
}

// getRaceSessions fetches race sessions from the F1 API. An empty year returns
// sessions from every season, which is what the years dropdown is built from.
func getRaceSessions(ctx context.Context, year string) ([]raceSession, error) {
	httpClient := &http.Client{
		Timeout: 10 * time.Second,
	}
	fmt.Printf("Getting race sessions for the year:%s\n", year)
	apiURL := "https://api.openf1.org/v1/sessions?session_name=Race"
	if year != "" {
		apiURL += "&year=" + url.QueryEscape(year)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("execute request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("f1 api returned status %d", resp.StatusCode)
	}
	var sessions []raceSession
	if err := json.NewDecoder(resp.Body).Decode(&sessions); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return sessions, nil
}

func getMeetings(ctx context.Context, year string) ([]meetings, error) {
	httpClient := &http.Client{
		Timeout: 10 * time.Second,
	}
	fmt.Printf("Getting Meetings for the year:%s\n", year)
	apiURL := "https://api.openf1.org/v1/meetings"
	if year != "" {
		apiURL += "?year=" + url.QueryEscape(year)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("execute request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("f1 api returned status %d", resp.StatusCode)
	}
	var meetings []meetings
	if err := json.NewDecoder(resp.Body).Decode(&meetings); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return meetings, nil
}

// getYears derives the distinct seasons available from the F1 API, newest
// first, so the dropdown is entirely backed by the Go backend.
func getYears(ctx context.Context) ([]int, error) {
	sessions, err := getMeetings(ctx, "")
	if err != nil {
		return nil, err
	}
	seen := make(map[int]struct{}, len(sessions))
	years := make([]int, 0, len(sessions))
	for _, session := range sessions {
		if _, ok := seen[session.Year]; ok {
			continue
		}
		seen[session.Year] = struct{}{}
		years = append(years, session.Year)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(years)))
	return years, nil

}

// effectiveYear falls back to the initial signal value if the client has not
// sent a selection yet.
func effectiveYear(year string) string {
	if year == "" {
		return defaultYear
	}
	return year
}

func toCard(m meetings) card {
	return card{
		Title:      m.CircuitShortName,
		Type:       m.CircuitType,
		Flag:       m.CountryFlag,
		Location:   m.CountryName,
		MeetingKey: m.MeetingKey,
	}
}

// renderCards renders the full grid of cards as HTML for the #cards container.
func renderCards(meetings []meetings) (string, error) {
	var sb strings.Builder
	for _, m := range meetings {
		if err := partialsTmpl.ExecuteTemplate(&sb, "card", toCard(m)); err != nil {
			return "", err
		}
	}
	return sb.String(), nil
}

// toDriverView adapts an OpenF1 driver to the template-facing view model.
func toDriverView(d drivers) driverView {
	return driverView{
		DriverNumber: d.DriverNumber,
		NameAcronym:  d.Name_Acronym,
		FullName:     strings.TrimSpace(d.FirstName + " " + d.LastName),
		TeamName:     d.TeamName,
		TeamColour:   normaliseTeamColour(d.TeamColour),
		AvatarURL:    d.AvatarURL,
	}
}

// normaliseTeamColour validates the upstream value before it is placed in a
// CSS custom property, and returns an empty string when it is not a hex colour.
func normaliseTeamColour(colour string) string {
	colour = strings.TrimPrefix(colour, "#")
	if len(colour) != 6 {
		return ""
	}
	for _, r := range colour {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		case r >= 'A' && r <= 'F':
		default:
			return ""
		}
	}
	return "#" + colour
}

// renderDriverDetail renders the detail pane for the selected driver.
func renderDriverDetail(view driverView) (string, error) {
	var sb strings.Builder
	if err := partialsTmpl.ExecuteTemplate(&sb, "driver-detail", view); err != nil {
		return "", err
	}
	return sb.String(), nil
}

// renderYears renders the <option> list for the #year select.
func renderYears(years []int, selected string) (string, error) {
	var sb strings.Builder
	for _, year := range years {
		option := yearOption{
			Year:     year,
			Selected: strconv.Itoa(year) == selected,
		}
		if err := yearOptionTmpl.Execute(&sb, option); err != nil {
			return "", err
		}
	}
	return sb.String(), nil
}

// handleYears is the one-shot SSE endpoint that fills the dropdown. The
// selectedYear signal is read first so the matching option is marked selected
// when Datastar patches the markup into the select.
func handleYears(w http.ResponseWriter, r *http.Request) {
	var sig yearSignal
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	sse := datastar.NewSSE(w, r)

	years, err := getYears(r.Context())
	if err != nil {
		log.Printf("get years: %v", err)
		return
	}
	html, err := renderYears(years, effectiveYear(sig.SelectedYear))
	if err != nil {
		log.Printf("render years: %v", err)
		return
	}
	if err := sse.PatchElements(html,
		datastar.WithSelector("#year"),
		datastar.WithModeInner(),
	); err != nil {
		log.Printf("patch years: %v", err)
	}
}

// buildDriverViews adapts OpenF1 drivers and attaches the URLs used by the
// page rows and the detail fragment.
func buildDriverViews(list []drivers, sessionKey int) []driverView {
	views := make([]driverView, 0, len(list))
	for _, d := range list {
		view := toDriverView(d)
		view.Href = fmt.Sprintf("/sessions/%d/drivers/%d", sessionKey, view.DriverNumber)
		view.DetailURL = fmt.Sprintf("/api/sessions/%d/drivers/%d", sessionKey, view.DriverNumber)
		views = append(views, view)
	}
	return views
}

// placeholderStats keeps the detail pane data-driven until real OpenF1
// statistics are wired in.
func placeholderStats(view driverView) []driverStat {
	return []driverStat{
		{Label: "Team", Value: view.TeamName},
		{Label: "Car number", Value: strconv.Itoa(view.DriverNumber)},
		{Label: "Abbreviation", Value: view.NameAcronym},
	}
}

// loadDriverView fetches the driver list for a session and returns the matching
// driver. found is false when the session exists but the driver does not.
func loadDriverView(ctx context.Context, sessionKey, driverNumber int) (view driverView, found bool, err error) {
	list, err := getDriversBySession(ctx, strconv.Itoa(sessionKey))
	if err != nil {
		return driverView{}, false, err
	}
	for _, d := range list {
		if d.DriverNumber == driverNumber {
			view = toDriverView(d)
			view.Stats = placeholderStats(view)
			return view, true, nil
		}
	}
	return driverView{}, false, nil
}

// renderPage renders a full page into a buffer first, so a template error can
// still return a clean 500 response.
func renderPage(w http.ResponseWriter, status int, tmpl *template.Template, name string, data any) {
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("render %s: %v", name, err)
		http.Error(w, "could not render page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if _, err := buf.WriteTo(w); err != nil {
		log.Printf("write %s: %v", name, err)
	}
}

// handleSessionPage renders the driver page for a race session. The optional
// driver number in the path is rendered on the server so deep links and
// refreshes show the selected driver immediately.
func handleSessionPage(w http.ResponseWriter, r *http.Request) {
	sessionKey, err := strconv.Atoi(r.PathValue("sessionKey"))
	if err != nil || sessionKey <= 0 {
		http.Error(w, "invalid session key", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	session, err := getSessionByKey(ctx, strconv.Itoa(sessionKey))
	if err != nil {
		if errors.Is(err, errSessionNotFound) {
			http.NotFound(w, r)
			return
		}
		log.Printf("get session %d: %v", sessionKey, err)
		http.Error(w, "could not load session", http.StatusBadGateway)
		return
	}

	list, err := getDriversBySession(ctx, strconv.Itoa(sessionKey))
	if err != nil {
		log.Printf("get drivers for session %d: %v", sessionKey, err)
		http.Error(w, "could not load drivers", http.StatusBadGateway)
		return
	}

	page := driversPage{
		Title:   fmt.Sprintf("Racewall — %s", session.CircuitShortName),
		Session: session,
		Drivers: buildDriverViews(list, sessionKey),
	}

	if driverNumberStr := r.PathValue("driverNumber"); driverNumberStr != "" {
		driverNumber, err := strconv.Atoi(driverNumberStr)
		if err != nil || driverNumber <= 0 {
			http.Error(w, "invalid driver number", http.StatusBadRequest)
			return
		}
		for i := range page.Drivers {
			if page.Drivers[i].DriverNumber == driverNumber {
				selected := page.Drivers[i]
				selected.Stats = placeholderStats(selected)
				page.Selected = &selected
				break
			}
		}
		if page.Selected == nil {
			http.NotFound(w, r)
			return
		}
	}

	renderPage(w, http.StatusOK, driversTmpl, "layout", page)
}

// patchDriverDetailError replaces the detail pane with a message so a failed
// fragment request does not leave stale content on screen.
func patchDriverDetailError(sse *datastar.ServerSentEventGenerator, message string) {
	html := fmt.Sprintf(`<p class="driver-profile__empty">%s</p>`, template.HTMLEscapeString(message))
	if err := sse.PatchElements(html,
		datastar.WithSelector("#driver-detail-content"),
		datastar.WithModeInner(),
	); err != nil {
		log.Printf("patch driver detail error: %v", err)
	}
}

// handleDriverFragment is the one-shot SSE endpoint used when a driver row is
// clicked. It returns only the detail pane, which Datastar patches in place.
func handleDriverFragment(w http.ResponseWriter, r *http.Request) {
	sessionKey, err := strconv.Atoi(r.PathValue("sessionKey"))
	if err != nil || sessionKey <= 0 {
		http.Error(w, "invalid session key", http.StatusBadRequest)
		return
	}
	driverNumber, err := strconv.Atoi(r.PathValue("driverNumber"))
	if err != nil || driverNumber <= 0 {
		http.Error(w, "invalid driver number", http.StatusBadRequest)
		return
	}

	// Signals are not needed for this endpoint, but reading them before the SSE
	// upgrade keeps the same contract as the other handlers.
	var sig struct{}
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	sse := datastar.NewSSE(w, r)

	view, found, err := loadDriverView(r.Context(), sessionKey, driverNumber)
	if err != nil {
		log.Printf("load driver %d in session %d: %v", driverNumber, sessionKey, err)
		patchDriverDetailError(sse, "Could not load driver details.")
		return
	}
	if !found {
		log.Printf("driver %d not found in session %d", driverNumber, sessionKey)
		patchDriverDetailError(sse, "This driver was not found in the selected session.")
		return
	}

	html, err := renderDriverDetail(view)
	if err != nil {
		log.Printf("render driver detail: %v", err)
		patchDriverDetailError(sse, "Could not render driver details.")
		return
	}
	if err := sse.PatchElements(html,
		datastar.WithSelector("#driver-detail-content"),
		datastar.WithModeInner(),
	); err != nil {
		log.Printf("patch driver detail: %v", err)
	}
}

// sendCards patches the #cards container and the client's signals.
func sendCards(sse *datastar.ServerSentEventGenerator, metrics []meetings) error {
	html, err := renderCards(metrics)
	if err != nil {
		return err
	}
	if err := sse.PatchElements(html,
		datastar.WithSelector("#cards"),
		datastar.WithModeInner(),
	); err != nil {
		return err
	}
	// Signals let the page show non-card metadata (e.g. the timestamp).
	return sse.MarshalAndPatchSignals(map[string]any{
		"lastUpdate": time.Now().Format("15:04:05"),
	})
}

// handleCardsStream is the SSE endpoint. On connect it immediately sends the
// cards, then keeps streaming updates every few seconds until the client
// disconnects.
func handleCardsStream(w http.ResponseWriter, r *http.Request) {
	// The stream is re-opened when the dropdown changes, so read the current
	// selection before upgrading the response to SSE.
	var sig yearSignal
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	sse := datastar.NewSSE(w, r)

	metrics, err := getMeetings(r.Context(), effectiveYear(sig.SelectedYear))
	if err != nil {
		log.Printf("get meetings: %v", err)
		return
	}
	if err := sendCards(sse, metrics); err != nil {
		log.Printf("send cards: %v", err)
		return
	}

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if sse.IsClosed() {
				return
			}
			if err := sendCards(sse, metrics); err != nil {
				return
			}
		}
	}
}

// refreshSignal is what the client sends when the Refresh button is pressed.
type refreshSignal struct {
	RefreshCount int    `json:"refreshCount"`
	SelectedYear string `json:"selectedYear"`
}

// handleCardsRefresh is an example of a POST endpoint: it reads the client
// signals, regenerates the data and patches the page in one response.
func handleCardsRefresh(w http.ResponseWriter, r *http.Request) {
	// ReadSignals must be called BEFORE NewSSE: the SSE upgrade
	// invalidates the request body.
	var sig refreshSignal
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	sse := datastar.NewSSE(w, r)

	metrics, err := getMeetings(r.Context(), effectiveYear(sig.SelectedYear))
	if err != nil {
		log.Printf("get meetings: %v", err)
		return
	}
	if err := sendCards(sse, metrics); err != nil {
		log.Printf("send cards: %v", err)
		return
	}
	_ = sse.MarshalAndPatchSignals(map[string]any{
		"refreshCount": sig.RefreshCount + 1,
	})
}

// handleMeetingPage resolves a meeting key (used by the dashboard cards) to
// that meeting's race session and redirects to the canonical session page, so
// the driver links generated there carry a real session_key.
func handleMeetingPage(w http.ResponseWriter, r *http.Request) {
	meetingKey := r.PathValue("meetingKey")
	if _, err := strconv.Atoi(meetingKey); err != nil {
		http.Error(w, "invalid meeting key", http.StatusBadRequest)
		return
	}
	session, err := fetchRaceSessionByMeetingKey(r.Context(), meetingKey)
	if err != nil {
		if errors.Is(err, errSessionNotFound) {
			http.NotFound(w, r)
			return
		}
		log.Printf("get race session for meeting %s: %v", meetingKey, err)
		http.Error(w, "could not load meeting", http.StatusBadGateway)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/sessions/%d", session.SessionKey), http.StatusFound)
}

// fetchRaceSessionByMeetingKey returns the Race session for a meeting, or
// errSessionNotFound when the meeting has no race session (e.g. pre-season
// testing meetings, which only have practice sessions).
func fetchRaceSessionByMeetingKey(ctx context.Context, meetingKey string) (raceSession, error) {
	httpClient := &http.Client{Timeout: 10 * time.Second}
	apiURL := fmt.Sprintf("https://api.openf1.org/v1/sessions?meeting_key=%s&session_name=Race", meetingKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return raceSession{}, fmt.Errorf("create request: %w", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return raceSession{}, fmt.Errorf("execute request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return raceSession{}, errSessionNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return raceSession{}, fmt.Errorf("f1 api returned status %d", resp.StatusCode)
	}
	var sessions []raceSession
	if err := json.NewDecoder(resp.Body).Decode(&sessions); err != nil {
		return raceSession{}, fmt.Errorf("decode response: %w", err)
	}
	if len(sessions) == 0 {
		return raceSession{}, errSessionNotFound
	}
	session := sessions[0]
	sessionCacheMu.Lock()
	sessionCache[strconv.Itoa(session.SessionKey)] = cachedSession{
		value:   session,
		expires: time.Now().Add(openF1CacheTTL),
	}
	sessionCacheMu.Unlock()
	return session, nil
}

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	renderPage(w, http.StatusOK, indexTmpl, "layout", pageMeta{Title: "Racewall — Dashboard"})
}

// getSessionByKey returns a cached session, fetching it from OpenF1 on a miss.
func getSessionByKey(ctx context.Context, sessionKey string) (raceSession, error) {
	sessionCacheMu.Lock()
	entry, ok := sessionCache[sessionKey]
	sessionCacheMu.Unlock()
	if ok && time.Now().Before(entry.expires) {
		return entry.value, nil
	}

	session, err := fetchSessionByKey(ctx, sessionKey)
	if err != nil {
		return raceSession{}, err
	}

	sessionCacheMu.Lock()
	sessionCache[sessionKey] = cachedSession{
		value:   session,
		expires: time.Now().Add(openF1CacheTTL),
	}
	sessionCacheMu.Unlock()
	return session, nil
}

// fetchSessionByKey fetches one session so the driver page can show race
// metadata. OpenF1 returns 404 (or an empty array) for an unknown key.
func fetchSessionByKey(ctx context.Context, sessionKey string) (raceSession, error) {
	httpClient := &http.Client{
		Timeout: 10 * time.Second,
	}
	apiURL := fmt.Sprintf("https://api.openf1.org/v1/sessions?session_key=%s", sessionKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return raceSession{}, fmt.Errorf("create request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return raceSession{}, fmt.Errorf("execute request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return raceSession{}, errSessionNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return raceSession{}, fmt.Errorf("f1 api returned status %d", resp.StatusCode)
	}

	var sessions []raceSession
	if err := json.NewDecoder(resp.Body).Decode(&sessions); err != nil {
		return raceSession{}, fmt.Errorf("decode response: %w", err)
	}
	if len(sessions) == 0 {
		return raceSession{}, errSessionNotFound
	}
	return sessions[0], nil
}

// getDriversBySession returns cached drivers for a session, fetching them from
// OpenF1 on a miss.
func getDriversBySession(ctx context.Context, sessionKey string) ([]drivers, error) {
	driversCacheMu.Lock()
	entry, ok := driversCache[sessionKey]
	driversCacheMu.Unlock()
	if ok && time.Now().Before(entry.expires) {
		return entry.value, nil
	}

	list, err := fetchDriversBySession(ctx, sessionKey)
	if err != nil {
		return nil, err
	}

	driversCacheMu.Lock()
	driversCache[sessionKey] = cachedDrivers{
		value:   list,
		expires: time.Now().Add(openF1CacheTTL),
	}
	driversCacheMu.Unlock()
	return list, nil
}

func fetchDriversBySession(ctx context.Context, sessionKey string) (drivers []drivers, drvierErr error) {
	httpClient := &http.Client{
		Timeout: 10 * time.Second,
	}
	fmt.Printf("Get drivers per race sessions:%s\n", sessionKey)
	apiURL := fmt.Sprintf("https://api.openf1.org/v1/drivers?session_key=%s", sessionKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("execute request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("f1 api returned status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&drivers); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return drivers, nil

}

func main() {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", handleIndex)
	mux.HandleFunc("GET /meetings/{meetingKey}", handleMeetingPage)
	mux.HandleFunc("GET /sessions/{sessionKey}", handleSessionPage)
	mux.HandleFunc("GET /sessions/{sessionKey}/drivers/{driverNumber}", handleSessionPage)
	mux.HandleFunc("GET /api/sessions/{sessionKey}/drivers/{driverNumber}", handleDriverFragment)
	mux.HandleFunc("GET /api/years", handleYears)
	mux.HandleFunc("GET /api/cards/stream", handleCardsStream)
	mux.HandleFunc("POST /api/cards/refresh", handleCardsRefresh)

	// Serve static assets (datastar.js, style.css) from the embedded web dir.
	staticFiles, err := fs.Sub(webFS, "web/static")
	if err != nil {
		log.Fatalf("static dir: %v", err)
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFiles))))

	//	addr := ":8080"
	addr := ":5173"
	log.Printf("racewall listening on http://localhost%s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}
