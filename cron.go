package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Panel-managed cron: jobs live in meta.json (source of truth); each save
// regenerates /etc/cron.d/gantry-<app>. Each job's command runs in a fresh
// one-off container (dokku --rm run) and appends "<timestamp> exit=<code>"
// to a per-job log the panel reads back as "last run".

var cronDir = env("GANTRY_CRON_DIR", "/etc/cron.d")

func cronLogDir() string { return filepath.Join(dataDir, "cronlog") }

type cronJob struct {
	ID       string `json:"id"`
	Schedule string `json:"schedule"`
	Command  string `json:"command"`
	Disabled bool   `json:"disabled,omitempty"` // kept in the list but not written to cron
	Last     string `json:"last,omitempty"`     // filled on read, not stored
}

type appMeta struct {
	Category   string    `json:"category,omitempty"`   // project the app belongs to
	Group      string    `json:"group,omitempty"`      // optional sub-group within the project
	DBSection  bool      `json:"db_section,omitempty"` // shown under Databases on the project page
	Jobs       []cronJob `json:"jobs,omitempty"`
	Repo       string    `json:"repo,omitempty"`
	Ref        string    `json:"ref,omitempty"`
	BuildDir   string    `json:"build_dir,omitempty"`
	Dockerfile string    `json:"dockerfile,omitempty"`
	Image      string    `json:"image,omitempty"`

	LastDeploy   string `json:"last_deploy,omitempty"` // RFC3339
	LastDeployOK bool   `json:"last_deploy_ok,omitempty"`

	MaintenanceTpl string `json:"maintenance_tpl,omitempty"` // last-used page template
}

var (
	metaMu sync.Mutex
	meta   = map[string]*appMeta{}
)

func metaPath() string { return filepath.Join(dataDir, "meta.json") }

func loadMeta() {
	if b, err := os.ReadFile(metaPath()); err == nil {
		json.Unmarshal(b, &meta)
	}
}

func saveMeta() error { // callers hold metaMu
	os.MkdirAll(dataDir, 0o755)
	b, _ := json.MarshalIndent(meta, "", "  ")
	return os.WriteFile(metaPath(), b, 0o644)
}

func getMeta(app string) *appMeta { // callers hold metaMu
	m := meta[app]
	if m == nil {
		m = &appMeta{}
		meta[app] = m
	}
	return m
}

// jobIDRe guards the one place a job ID reaches the filesystem and the crontab
// line. Without it a crafted ID ("../../etc/cron.d/x") escapes the log dir and
// root cron writes wherever it points.
var jobIDRe = regexp.MustCompile(`^[a-zA-Z0-9]{1,32}$`)

func newJobID() string {
	b := make([]byte, 5)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// normalizeJobIDs replaces missing, malformed or duplicate IDs in place, so
// every job maps to its own log file inside cronLogDir.
func normalizeJobIDs(jobs []cronJob) {
	seen := map[string]bool{}
	for i := range jobs {
		if !jobIDRe.MatchString(jobs[i].ID) || seen[jobs[i].ID] {
			jobs[i].ID = newJobID()
		}
		seen[jobs[i].ID] = true
	}
}

func validSchedule(s string) bool {
	if strings.HasPrefix(s, "@") { // @daily, @hourly, ...
		return len(strings.Fields(s)) == 1
	}
	return len(strings.Fields(s)) == 5
}

func writeCronFile(app string, jobs []cronJob) error {
	normalizeJobIDs(jobs)
	path := filepath.Join(cronDir, "gantry-"+app)
	active := 0
	for _, j := range jobs {
		if !j.Disabled {
			active++
		}
	}
	if active == 0 {
		os.Remove(path)
		return nil
	}
	if err := os.MkdirAll(cronLogDir(), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(cronDir, 0o755); err != nil { // no-op on real /etc/cron.d
		return err
	}
	var b strings.Builder
	b.WriteString("# managed by gantry, edit via the panel, not by hand\nSHELL=/bin/sh\nPATH=/usr/local/bin:/usr/bin:/bin\n")
	for _, j := range jobs {
		if j.Disabled {
			continue
		}
		logf := filepath.Join(cronLogDir(), app+"-"+j.ID+".log")
		inner := fmt.Sprintf("dokku --rm run %s %s; echo \"$(date -Is) exit=$?\" >> %s", app, j.Command, logf)
		inner = strings.ReplaceAll(inner, "'", `'\''`)
		inner = strings.ReplaceAll(inner, "%", `\%`) // % is newline in crontab lines
		fmt.Fprintf(&b, "%s root sh -c '%s'\n", j.Schedule, inner)
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

type cronRun struct {
	T       int64  `json:"t"` // unix ms
	OK      bool   `json:"ok"`
	Command string `json:"command"`
}

// handleCronHistory returns every logged run of the app's cron jobs in the
// past N hours, for the timeline on the Cron tab.
func handleCronHistory(w http.ResponseWriter, r *http.Request) {
	name, ok := appName(w, r)
	if !ok {
		return
	}
	hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
	if hours < 1 || hours > 24*30 {
		hours = 24 * 7
	}
	from := time.Now().Add(-time.Duration(hours) * time.Hour)
	metaMu.Lock()
	jobs := make([]cronJob, len(getMeta(name).Jobs))
	copy(jobs, getMeta(name).Jobs)
	metaMu.Unlock()
	runs := []cronRun{}
	if mockMode {
		// fabricated history: hourly runs for the first job, daily for the
		// rest, with an occasional failure
		for ji, j := range jobs {
			step := time.Hour
			if ji > 0 {
				step = 24 * time.Hour
			}
			for t := from.Truncate(step); t.Before(time.Now()); t = t.Add(step) {
				runs = append(runs, cronRun{t.UnixMilli(), (t.Unix()/int64(step.Seconds()))%9 != 3, j.Command})
			}
		}
	} else {
		for _, j := range jobs {
			b, err := os.ReadFile(filepath.Join(cronLogDir(), name+"-"+j.ID+".log"))
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(b), "\n") {
				ts, rest, found := strings.Cut(strings.TrimSpace(line), " ")
				if !found {
					continue
				}
				t, err := time.Parse(time.RFC3339, ts)
				if err != nil || t.Before(from) {
					continue
				}
				runs = append(runs, cronRun{t.UnixMilli(), strings.Contains(rest, "exit=0"), j.Command})
			}
		}
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].T < runs[j].T })
	writeJSON(w, map[string]any{"runs": runs})
}

func lastRun(app, id string) string {
	b, err := os.ReadFile(filepath.Join(cronLogDir(), app+"-"+id+".log"))
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(b))
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return s
}
