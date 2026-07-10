// ffhfind queries the Firefox history database using natural language.
//
// Usage:
//
//	ffhfind "how many times did I visit github last week"
//
// It locates the default Firefox profile, copies its places.sqlite to /tmp to
// avoid locking, extracts the schema, asks an LLM to turn the natural-language
// question into a SQL query, runs it, renders the results as HTML and opens the
// file with xdg-open.
package main

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const verbose = false

func main() {
	if len(os.Args) < 2 || strings.TrimSpace(strings.Join(os.Args[1:], " ")) == "" {
		printHelp()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "help", "-h", "-help", "--help":
		printHelp()

	case "hist":
		if err := showHistory(strings.TrimSpace(strings.Join(os.Args[2:], " "))); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}

	case "run":
		n, err := strconv.Atoi(strings.TrimSpace(strings.Join(os.Args[2:], " ")))
		if err != nil {
			fmt.Fprintf(os.Stderr, "usage: %s run <history id>\n", filepath.Base(os.Args[0]))
			os.Exit(2)
		}
		if err := runStoredQuery(n); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}

	default:
		if err := run(strings.Join(os.Args[1:], " ")); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	}
}

// printHelp writes a succinct usage summary to stdout.
func printHelp() {
	prog := filepath.Base(os.Args[0])
	fmt.Printf(`%s - query your Firefox history with natural language

Usage:
  %s <question>     Ask a question; an LLM turns it into SQL, runs it against
                    your Firefox history and opens the results in a browser.
  %s hist           Show the 10 most recent queries from the history.
  %s hist <text>    Show past queries whose question contains <text>.
  %s run <id>       Re-run the SQL query stored under history entry <id>.
  %s help           Show this help.

History is kept in $HOME/.config/ffhfind.hist.

An LLM API key is required; the first one found is used:
  ANTHROPIC_API_KEY, OPENAI_API_KEY, MISTRAL_API_KEY.
`, prog, prog, prog, prog, prog, prog)
}

func run(userQuery string) error {
	db, cleanup, err := openPlacesDB()
	if err != nil {
		return err
	}
	defer cleanup()

	schema, err := readSchema(db)
	if err != nil {
		return fmt.Errorf("reading schema: %w", err)
	}

	provider, err := pickProvider()
	if err != nil {
		return err
	}
	if verbose {
		fmt.Fprintf(os.Stderr, "asking %s to generate SQL...\n", provider.name)
	}

	sqlQuery, err := provider.generateSQL(userQuery, schema)
	if err != nil {
		return fmt.Errorf("generating SQL: %w", err)
	}
	if verbose {
		fmt.Fprintf(os.Stderr, "generated SQL:\n%s\n", sqlQuery)
	}

	if err := recordHistory(userQuery, provider.name, sqlQuery); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not record history: %v\n", err)
	}

	return runAndShow(db, userQuery, sqlQuery)
}

// runStoredQuery re-runs the SQL query stored in history entry n against the
// Firefox history database and displays the results.
func runStoredQuery(n int) error {
	userQuery, sqlQuery, err := historyEntry(n)
	if err != nil {
		return err
	}
	if verbose {
		fmt.Fprintf(os.Stderr, "re-running history entry %d:\n  Q: %s\n  SQL: %s\n", n, userQuery, sqlQuery)
	}

	db, cleanup, err := openPlacesDB()
	if err != nil {
		return err
	}
	defer cleanup()

	return runAndShow(db, userQuery, sqlQuery)
}

// openPlacesDB copies the Firefox history database to /tmp and opens it. The
// returned cleanup func closes the connection and removes the temp copy.
func openPlacesDB() (*sql.DB, func(), error) {
	dbPath, err := findPlacesDB()
	if err != nil {
		return nil, nil, fmt.Errorf("locating Firefox history database: %w", err)
	}
	if verbose {
		fmt.Fprintf(os.Stderr, "using history database: %s\n", dbPath)
	}

	tmpDB, err := copyToTmp(dbPath)
	if err != nil {
		return nil, nil, fmt.Errorf("copying database: %w", err)
	}

	db, err := sql.Open("sqlite3", "file:"+tmpDB)
	if err != nil {
		os.Remove(tmpDB)
		return nil, nil, fmt.Errorf("opening database: %w", err)
	}
	cleanup := func() {
		db.Close()
		os.Remove(tmpDB)
	}
	return db, cleanup, nil
}

// runAndShow executes sqlQuery against db, renders the results as HTML and
// opens them with xdg-open.
func runAndShow(db *sql.DB, userQuery, sqlQuery string) error {
	cols, rows, err := runQuery(db, sqlQuery)
	if err != nil {
		return fmt.Errorf("running query: %w", err)
	}

	htmlPath, err := writeHTML(userQuery, sqlQuery, cols, rows)
	if err != nil {
		return fmt.Errorf("writing HTML: %w", err)
	}
	if verbose {
		fmt.Fprintf(os.Stderr, "results written to: %s\n", htmlPath)
	}

	if err := exec.Command("xdg-open", htmlPath).Start(); err != nil {
		return fmt.Errorf("opening results with xdg-open: %w", err)
	}
	return nil
}

// histDBPath returns the path to the history database, creating its parent
// directory if necessary.
func histDBPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".config")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return filepath.Join(dir, "ffhfind.hist"), nil
}

// recordHistory appends the user's question and the generated SQL to the
// history database at $HOME/.config/ffhfind.hist, creating it if necessary.
func recordHistory(userQuery, providerName, sqlQuery string) error {
	histPath, err := histDBPath()
	if err != nil {
		return err
	}

	db, err := sql.Open("sqlite3", "file:"+histPath)
	if err != nil {
		return err
	}
	defer db.Close()

	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS history (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		created_at TEXT NOT NULL,
		query TEXT NOT NULL,
		provider TEXT NOT NULL,
		sql_query TEXT NOT NULL
	)`); err != nil {
		return err
	}

	_, err = db.Exec(
		`INSERT INTO history (created_at, query, provider, sql_query) VALUES (?, ?, ?, ?)`,
		time.Now().Format(time.RFC3339), userQuery, providerName, sqlQuery,
	)
	return err
}

// historyEntry returns the stored question and SQL query for the history entry
// with the given rowid.
func historyEntry(n int) (userQuery, sqlQuery string, err error) {
	histPath, err := histDBPath()
	if err != nil {
		return "", "", err
	}
	if _, err := os.Stat(histPath); err != nil {
		return "", "", fmt.Errorf("no history yet")
	}

	db, err := sql.Open("sqlite3", "file:"+histPath+"?mode=ro")
	if err != nil {
		return "", "", err
	}
	defer db.Close()

	err = db.QueryRow(`SELECT query, sql_query FROM history WHERE rowid = ?`, n).Scan(&userQuery, &sqlQuery)
	if err == sql.ErrNoRows {
		return "", "", fmt.Errorf("no history entry with id %d", n)
	}
	return userQuery, sqlQuery, err
}

// showHistory prints history entries to stdout. With an empty search it shows
// the 10 most recent entries; otherwise it shows entries whose question
// contains search as a substring (case-insensitive), most recent first.
func showHistory(search string) error {
	histPath, err := histDBPath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(histPath); err != nil {
		fmt.Println("no history yet")
		return nil
	}

	db, err := sql.Open("sqlite3", "file:"+histPath+"?mode=ro")
	if err != nil {
		return err
	}
	defer db.Close()

	var rows *sql.Rows
	if search == "" {
		rows, err = db.Query(`SELECT rowid, created_at, query
			FROM history ORDER BY id DESC LIMIT 10`)
	} else {
		rows, err = db.Query(`SELECT rowid, created_at, query
			FROM history WHERE query LIKE '%' || ? || '%'
			ORDER BY id DESC`, search)
	}
	if err != nil {
		return err
	}
	defer rows.Close()

	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	n := 0
	for rows.Next() {
		var rowId int
		var createdAt, query string
		if err := rows.Scan(&rowId, &createdAt, &query); err != nil {
			return err
		}
		date, _, _ := strings.Cut(createdAt, "T")
		fmt.Fprintf(tw, "%d\t%s\t%s\n", rowId, date, query)
		n++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if n == 0 {
		fmt.Println("no matching history entries")
	}
	return nil
}

// findPlacesDB returns the path to places.sqlite for the default Firefox
// profile of the current user.
func findPlacesDB() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	// Standard Firefox location on Linux; also try the snap location.
	roots := []string{
		filepath.Join(home, ".mozilla", "firefox"),
		filepath.Join(home, "snap", "firefox", "common", ".mozilla", "firefox"),
	}
	var lastErr error
	for _, root := range roots {
		if _, err := os.Stat(root); err != nil {
			lastErr = err
			continue
		}
		profile, err := defaultProfilePath(root)
		if err != nil {
			lastErr = err
			continue
		}
		db := filepath.Join(profile, "places.sqlite")
		if _, err := os.Stat(db); err != nil {
			lastErr = err
			continue
		}
		return db, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no Firefox profile directory found")
	}
	return "", lastErr
}

// defaultProfilePath parses profiles.ini under root and returns the absolute
// path of the default profile directory.
//
// Firefox determines the default profile as follows: an [Install*] section's
// Default= key names the profile used by that installation; otherwise a profile
// with Default=1 is the (legacy) default. We prefer the Install default, then a
// Default=1 profile, then a profile literally named "default".
func defaultProfilePath(root string) (string, error) {
	f, err := os.Open(filepath.Join(root, "profiles.ini"))
	if err != nil {
		return "", err
	}
	defer f.Close()

	type section struct {
		name string
		kv   map[string]string
	}
	var sections []section
	var cur *section
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sections = append(sections, section{name: line[1 : len(line)-1], kv: map[string]string{}})
			cur = &sections[len(sections)-1]
			continue
		}
		if cur == nil {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			cur.kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}

	resolve := func(pathVal string, isRelative bool) string {
		if isRelative {
			return filepath.Join(root, pathVal)
		}
		return pathVal
	}
	// Look up a profile's on-disk path from its Path= value.
	profilePath := func(pathVal string) string {
		for _, s := range sections {
			if strings.HasPrefix(s.name, "Profile") && s.kv["Path"] == pathVal {
				return resolve(pathVal, s.kv["IsRelative"] == "1")
			}
		}
		// Not listed as its own section; assume relative to root.
		return filepath.Join(root, pathVal)
	}

	// 1. [Install*] Default= wins.
	for _, s := range sections {
		if strings.HasPrefix(s.name, "Install") {
			if p := s.kv["Default"]; p != "" {
				return profilePath(p), nil
			}
		}
	}
	// 2. A profile with Default=1.
	for _, s := range sections {
		if strings.HasPrefix(s.name, "Profile") && s.kv["Default"] == "1" {
			return resolve(s.kv["Path"], s.kv["IsRelative"] == "1"), nil
		}
	}
	// 3. A profile literally named "default".
	for _, s := range sections {
		if strings.HasPrefix(s.name, "Profile") && strings.EqualFold(s.kv["Name"], "default") {
			return resolve(s.kv["Path"], s.kv["IsRelative"] == "1"), nil
		}
	}
	return "", fmt.Errorf("could not determine default profile in %s", root)
}

// copyToTmp copies src into a temp file in /tmp and returns its path.
func copyToTmp(src string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()

	out, err := os.CreateTemp("", "ffhfind-*.sqlite")
	if err != nil {
		return "", err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		os.Remove(out.Name())
		return "", err
	}
	return out.Name(), nil
}

// readSchema returns the CREATE statements for every table in the database.
func readSchema(db *sql.DB) (string, error) {
	rows, err := db.Query(`SELECT sql FROM sqlite_master WHERE type='table' AND sql IS NOT NULL ORDER BY name`)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var b strings.Builder
	for rows.Next() {
		var stmt string
		if err := rows.Scan(&stmt); err != nil {
			return "", err
		}
		b.WriteString(stmt)
		b.WriteString(";\n\n")
	}
	return b.String(), rows.Err()
}

// runQuery executes q and returns the column names and rows as strings.
func runQuery(db *sql.DB, q string) ([]string, [][]string, error) {
	rows, err := db.Query(q)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, nil, err
	}

	var out [][]string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, err
		}
		rec := make([]string, len(cols))
		for i, v := range vals {
			rec[i] = formatValue(v)
		}
		out = append(out, rec)
	}
	return cols, out, rows.Err()
}

// formatValue renders a scanned SQL value as a string.
func formatValue(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case []byte:
		return string(t)
	case string:
		return t
	case int64:
		return fmt.Sprintf("%d", t)
	case float64:
		return fmt.Sprintf("%g", t)
	case time.Time:
		return t.Format(time.RFC3339)
	case bool:
		return fmt.Sprintf("%t", t)
	default:
		return fmt.Sprintf("%v", t)
	}
}

// writeHTML renders the results into an HTML file in /tmp and returns its path.
func writeHTML(userQuery, sqlQuery string, cols []string, rows [][]string) (string, error) {
	var b strings.Builder
	b.WriteString(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Firefox history query</title>
<style>
  body { font-family: system-ui, sans-serif; margin: 2rem; color: #1a1a1a; }
  h1 { font-size: 1.3rem; }
  .meta { color: #555; }
  pre { background: #f4f4f4; padding: 0.8rem 1rem; border-radius: 6px; overflow-x: auto; }
  table { border-collapse: collapse; width: 100%; margin-top: 1rem; }
  th, td { border: 1px solid #ddd; padding: 6px 10px; text-align: left; vertical-align: top; font-size: 0.9rem; }
  th { background: #f0f0f0; position: sticky; top: 0; }
  tr:nth-child(even) td { background: #fafafa; }
  a { color: #0645ad; word-break: break-all; }
  .count { color: #555; margin-top: 0.5rem; }
</style>
</head>
<body>
`)
	fmt.Fprintf(&b, "<h1>Firefox history query</h1>\n")
	fmt.Fprintf(&b, "<p class=\"meta\">Question:</p>\n<pre>%s</pre>\n", html.EscapeString(userQuery))
	fmt.Fprintf(&b, "<p class=\"meta\">Generated SQL:</p>\n<pre>%s</pre>\n", html.EscapeString(sqlQuery))
	fmt.Fprintf(&b, "<p class=\"count\">%d row(s)</p>\n", len(rows))

	b.WriteString("<table>\n<thead>\n<tr>")
	for _, c := range cols {
		fmt.Fprintf(&b, "<th>%s</th>", html.EscapeString(c))
	}
	b.WriteString("</tr>\n</thead>\n<tbody>\n")
	for _, r := range rows {
		b.WriteString("<tr>")
		for _, cell := range r {
			fmt.Fprintf(&b, "<td>%s</td>", cellHTML(cell))
		}
		b.WriteString("</tr>\n")
	}
	b.WriteString("</tbody>\n</table>\n</body>\n</html>\n")

	f, err := os.CreateTemp("", "ffhfind-*.html")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.WriteString(b.String()); err != nil {
		return "", err
	}
	return f.Name(), nil
}

// cellHTML escapes a cell value, turning URLs into clickable links.
func cellHTML(s string) string {
	esc := html.EscapeString(s)
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		return fmt.Sprintf(`<a href="%s">%s</a>`, esc, esc)
	}
	return esc
}

var codeFence = regexp.MustCompile("(?s)```(?:sql)?\\s*(.*?)```")

// extractSQL strips markdown code fences and surrounding prose from an LLM
// response, returning the bare SQL statement.
func extractSQL(s string) string {
	s = strings.TrimSpace(s)
	if m := codeFence.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	return strings.TrimSpace(s)
}

const promptTemplate = `You are an expert in SQLite and the Firefox "places.sqlite" history database.
Given the database schema and a question, write a single SQLite SELECT query that answers it.

Rules:
- Output ONLY the SQL query. No explanation, no markdown fences.
- Use only SELECT statements. Never modify the database.
- Date/time columns such as moz_places.last_visit_date and moz_historyvisits.visit_date are PRTime: microseconds since the Unix epoch (1970-01-01 UTC). To convert to a readable local time use: datetime(column/1000000, 'unixepoch', 'localtime'). To compare against "now" use strftime('%%s','now')*1000000.
- URLs live in moz_places.url, page titles in moz_places.title, individual visits in moz_historyvisits (visit_date, place_id -> moz_places.id).
- Prefer returning human-readable columns (title, url, readable dates, counts) and add a reasonable LIMIT (e.g. 200) unless the question implies an aggregate.

Schema:
%s

Question: %s

SQL:`

func buildPrompt(userQuery, schema string) string {
	return fmt.Sprintf(promptTemplate, schema, userQuery)
}

// provider wraps an LLM backend capable of turning a question into SQL.
type provider struct {
	name        string
	generateSQL func(userQuery, schema string) (string, error)
}

// pickProvider selects an LLM backend based on which API key is present.
func pickProvider() (*provider, error) {
	if k := os.Getenv("ANTHROPIC_API_KEY"); k != "" {
		return &provider{name: "Anthropic", generateSQL: anthropicGenerate(k)}, nil
	}
	if k := os.Getenv("OPENAI_API_KEY"); k != "" {
		return &provider{name: "OpenAI", generateSQL: openAICompatGenerate(k, "https://api.openai.com/v1/chat/completions", envOr("OPENAI_MODEL", "gpt-5-mini"))}, nil
	}
	if k := os.Getenv("MISTRAL_API_KEY"); k != "" {
		return &provider{name: "Mistral", generateSQL: openAICompatGenerate(k, "https://api.mistral.ai/v1/chat/completions", envOr("MISTRAL_MODEL", "mistral-large-latest"))}, nil
	}
	return nil, fmt.Errorf("no LLM API key found; set ANTHROPIC_API_KEY, OPENAI_API_KEY or MISTRAL_API_KEY")
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

var httpClient = &http.Client{Timeout: 60 * time.Second}

// anthropicGenerate returns a generateSQL func backed by the Anthropic Messages API.
func anthropicGenerate(key string) func(string, string) (string, error) {
	return func(userQuery, schema string) (string, error) {
		reqBody := map[string]any{
			"model":      envOr("ANTHROPIC_MODEL", "claude-sonnet-5"),
			"max_tokens": 1024,
			"messages": []map[string]string{
				{"role": "user", "content": buildPrompt(userQuery, schema)},
			},
		}
		body, _ := json.Marshal(reqBody)
		req, err := http.NewRequest("POST", "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("content-type", "application/json")
		req.Header.Set("x-api-key", key)
		req.Header.Set("anthropic-version", "2023-06-01")

		raw, err := doJSON(req)
		if err != nil {
			return "", err
		}
		var out struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", err
		}
		if len(out.Content) == 0 {
			return "", fmt.Errorf("empty response from Anthropic")
		}
		return extractSQL(out.Content[0].Text), nil
	}
}

// openAICompatGenerate returns a generateSQL func backed by any OpenAI
// chat-completions compatible endpoint (OpenAI, Mistral, ...).
func openAICompatGenerate(key, url, model string) func(string, string) (string, error) {
	return func(userQuery, schema string) (string, error) {
		reqBody := map[string]any{
			"model":       model,
			"temperature": 1,
			"messages": []map[string]string{
				{"role": "user", "content": buildPrompt(userQuery, schema)},
			},
		}
		body, _ := json.Marshal(reqBody)
		req, err := http.NewRequest("POST", url, bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("content-type", "application/json")
		req.Header.Set("authorization", "Bearer "+key)

		raw, err := doJSON(req)
		if err != nil {
			return "", err
		}
		var out struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", err
		}
		if len(out.Choices) == 0 {
			return "", fmt.Errorf("empty response from %s", url)
		}
		return extractSQL(out.Choices[0].Message.Content), nil
	}
}

// doJSON sends req and returns the response body, erroring on non-2xx status.
func doJSON(req *http.Request) ([]byte, error) {
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("LLM API returned %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}
