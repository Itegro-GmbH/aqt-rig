package hub

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/Aquitano/aqt-rig/internal/config"
)

//go:embed templates/*.html
var templateFiles embed.FS

var pages = func() map[string]*template.Template {
	out := map[string]*template.Template{}
	for _, name := range []string{"message", "index", "new", "machine"} {
		out[name] = template.Must(template.ParseFS(templateFiles, "templates/layout.html", "templates/"+name+".html"))
	}
	return out
}()

type pageData struct {
	Viewer  *viewer
	Version string
	Body    any
}

type messagePage struct {
	Title, Text string
}

func (s *Server) render(w http.ResponseWriter, status int, name string, v *viewer, body any) {
	var b bytes.Buffer
	if err := pages[name].ExecuteTemplate(&b, "layout", pageData{Viewer: v, Version: s.version, Body: body}); err != nil {
		s.log.Error("render a page", "page", name, "error", err)
		http.Error(w, "the hub could not render this page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b.Bytes())
}

// page renders a page for someone who may not be logged in.
func (s *Server) page(w http.ResponseWriter, _ *http.Request, status int, name string, body any) {
	s.render(w, status, name, nil, body)
}

type indexRow struct {
	ID, Host, OS, Profile, Version string
	Health                         Health
	Issues                         []string
	LastReport, Event, LastOK      string
}

type healthCount struct {
	Health Health
	N      int
}

type indexPage struct {
	Rows   []indexRow
	Counts []healthCount
}

var healthOrder = []Health{Failing, Silent, NeedsAttention, Waiting, Healthy}

func (s *Server) handleIndex(w http.ResponseWriter, _ *http.Request, v viewer) {
	now := s.now()
	var p indexPage
	counts := map[Health]int{}
	for _, m := range s.store.Machines() {
		a := Assess(m, now)
		counts[a.Health]++
		row := indexRow{ID: m.ID, Health: a.Health, Issues: a.Issues, Profile: m.Profile}
		if m.Last != nil {
			row.LastReport, row.Event = Ago(now, m.Last.At), m.Last.Event
			if r, err := ParseReport(m.Last.Body); err == nil {
				st := r.Status
				row.Host, row.OS, row.Version = st.Machine.Name, string(st.Machine.OS), st.Machine.AqtRigVersion
				if st.Machine.Profile != "" {
					row.Profile = st.Machine.Profile
				}
				if st.Sync.LastOKAt != nil {
					row.LastOK = Ago(now, *st.Sync.LastOKAt)
				}
			}
		}
		p.Rows = append(p.Rows, row)
	}
	for _, h := range healthOrder {
		if counts[h] > 0 {
			p.Counts = append(p.Counts, healthCount{h, counts[h]})
		}
	}
	s.render(w, http.StatusOK, "index", &v, p)
}

type newPage struct {
	Error, ID, Profile string
	// Profiles are the choices of a dropdown; without them the form has a text field.
	Profiles profileList
	// ReadAgo is how long ago the hub read the profiles.
	ReadAgo         string
	Repo, DeployKey string
}

func (s *Server) newPage(list profileList) newPage {
	p := newPage{Profiles: list, Repo: s.cfg.ConfigRepo, DeployKey: s.profiles.PublicKey}
	if !list.ReadAt.IsZero() {
		p.ReadAgo = Ago(s.now(), list.ReadAt)
	}
	return p
}

func (s *Server) handleNewForm(w http.ResponseWriter, r *http.Request, v viewer) {
	s.render(w, http.StatusOK, "new", &v, s.newPage(s.profiles.current(r.Context())))
}

func (s *Server) handleAdd(w http.ResponseWriter, r *http.Request, v viewer) {
	id, profile := strings.TrimSpace(r.PostFormValue("id")), strings.TrimSpace(r.PostFormValue("profile"))
	form := s.newPage(s.profiles.cached())
	form.ID, form.Profile = id, profile
	if form.Error = checkNewMachine(id, profile, form.Profiles); form.Error != "" {
		s.render(w, http.StatusBadRequest, "new", &v, form)
		return
	}
	err := s.store.Add(Machine{ID: id, Profile: profile, CreatedAt: s.now().UTC(), CreatedBy: v.Login})
	if errors.Is(err, ErrMachineExists) {
		form.Error = "A machine with this id exists. Open it to make a new install command, or pick another id."
		s.render(w, http.StatusConflict, "new", &v, form)
		return
	}
	if err != nil {
		s.fail(w, "add a machine", err)
		return
	}
	s.log.Info("machine added", "machine", id, "by", v.Login)
	s.showWithCommand(w, r, v, id)
}

func (s *Server) handleNewInstall(w http.ResponseWriter, r *http.Request, v viewer) {
	s.showWithCommand(w, r, v, r.PathValue("id"))
}

func (s *Server) showWithCommand(w http.ResponseWriter, r *http.Request, v viewer, id string) {
	command, err := s.newInstall(id)
	if errors.Is(err, ErrUnknownMachine) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, "make an install command", err)
		return
	}
	m, _ := s.store.Machine(id)
	p := s.machinePage(m)
	p.Command, p.CommandValid = command, Duration(InstallValid)
	s.render(w, http.StatusOK, "machine", &v, p)
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request, v viewer) {
	id := r.PathValue("id")
	if config.CheckID(id) != nil {
		http.NotFound(w, r)
		return
	}
	if r.PostFormValue("confirm") != id {
		//nolint:gosec // CheckID allows only letters, digits, dots, dashes and underscores, so the target stays on the hub.
		http.Redirect(w, r, "/machines/"+id, http.StatusSeeOther)
		return
	}
	err := s.store.Delete(id)
	if errors.Is(err, ErrUnknownMachine) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, "remove a machine", err)
		return
	}
	s.log.Info("machine removed", "machine", id, "by", v.Login)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) fail(w http.ResponseWriter, what string, err error) {
	s.log.Error(what, "error", err)
	http.Error(w, "the hub could not "+what, http.StatusInternalServerError)
}

type historyRow struct {
	At, Ago, Event, Source, Summary string
	Health                          Health
}

type machinePageData struct {
	ID                                     string
	Health                                 Health
	Issues                                 []string
	Host, OS, Profile, ProfileSource       string
	InitProfile, Version, Repo, Head       string
	Sync, LastOK, Apply, Timer, LastReport string
	Added, InstallState, Raw               string
	History                                []historyRow
	Command, CommandValid                  string
}

func (s *Server) handleMachine(w http.ResponseWriter, r *http.Request, v viewer) {
	m, ok := s.store.Machine(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.render(w, http.StatusOK, "machine", &v, s.machinePage(m))
}

func (s *Server) machinePage(m Machine) machinePageData {
	now := s.now()
	a := Assess(m, now)
	p := machinePageData{
		ID: m.ID, Health: a.Health, Issues: a.Issues, InitProfile: m.Profile,
		Added: Ago(now, m.CreatedAt) + " by " + m.CreatedBy,
	}
	if m.Install != nil {
		p.InstallState = "works until " + m.Install.ExpiresAt.Format(time.RFC1123)
		if m.Install.FetchedAt != nil {
			p.InstallState += ", fetched " + Ago(now, *m.Install.FetchedAt)
		}
	}
	for _, e := range m.History {
		p.History = append(p.History, historyRow{At: e.At.Format(time.RFC3339), Ago: Ago(now, e.At), Event: e.Event, Source: e.Source, Summary: e.Summary, Health: e.Health})
	}
	if m.Last == nil {
		return p
	}
	p.LastReport = Ago(now, m.Last.At) + " after " + m.Last.Event
	var pretty bytes.Buffer
	if json.Indent(&pretty, m.Last.Body, "", "  ") == nil {
		p.Raw = pretty.String()
	}
	r, err := ParseReport(m.Last.Body)
	if err != nil {
		return p
	}
	st := r.Status
	p.Host, p.OS, p.Version = st.Machine.Name, string(st.Machine.OS), st.Machine.AqtRigVersion
	p.Profile, p.ProfileSource = st.Machine.Profile, string(st.Machine.ProfileSource)
	p.Repo, p.Head = st.Repo.Path, shortHash(st.Repo.Head)
	p.Sync, p.Apply, p.Timer = string(st.Sync.State), string(st.Apply.State), string(st.Timer.State)
	if st.Sync.LastOKAt != nil {
		p.LastOK = Ago(now, *st.Sync.LastOKAt)
	}
	return p
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}
