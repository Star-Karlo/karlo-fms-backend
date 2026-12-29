//go:build integration

package dashcam

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// voicePlatform stands in for the telemetry service: packages and voice jobs.
type voicePlatform struct {
	sync.Mutex
	packages []string // still on the camera platform
	uploads  int
	jobs     []map[string]any
	state    map[string]string // job id -> state; pending when missing
	fail     string            // "upload" or "queue"
	slow     time.Duration
}

func (p *voicePlatform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	time.Sleep(p.slow)
	p.Lock()
	defer p.Unlock()
	const files, jobs = "/v1/dashcams/voice-files", "/v1/dashcams/control-jobs"
	switch {
	case r.Method == http.MethodPost && r.URL.Path == files && p.fail != "upload":
		f, h, err := r.FormFile("file")
		if err != nil || !strings.HasSuffix(h.Filename, ".tar") || r.FormValue("name") == "" || r.FormValue("actor") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.Copy(io.Discard, f)
		p.uploads++
		no := fmt.Sprintf("kv%d", p.uploads)
		p.packages = append(p.packages, no)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"voice_package_no": no})
	case r.Method == http.MethodDelete:
		no := strings.TrimPrefix(r.URL.Path, files+"/")
		p.packages = slices.DeleteFunc(p.packages, func(s string) bool { return s == no })
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && r.URL.Path == jobs && p.fail != "queue":
		var j map[string]any
		_ = json.NewDecoder(r.Body).Decode(&j)
		p.jobs = append(p.jobs, j)
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]string{"job_id": fmt.Sprintf("cj_%d", len(p.jobs))})
	case r.Method == http.MethodGet:
		s := p.state[strings.TrimPrefix(r.URL.Path, jobs+"/")]
		if s == "gone" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if s == "" {
			s = "pending"
		}
		_, _ = fmt.Fprintf(w, `{"targets":[{"device_id":"x","status":%q}]}`, s)
	default:
		w.WriteHeader(http.StatusBadGateway)
	}
}

type voiceFixture struct {
	t    *testing.T
	pool *db.Pool
	p    *voicePlatform
	tel  *telemetry.Client
	h    http.Handler
	loop *VoiceLoop
}

func newVoiceFixture(t *testing.T) voiceFixture {
	pool := dbtest.Open(t)
	p := &voicePlatform{state: map[string]string{}}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	tel := telemetry.NewClient(srv.URL, "", 5*time.Second)
	h := (&Handler{pool: pool, tel: tel}).WithNames(people{"rina": "Rina Planner"})
	return voiceFixture{t: t, pool: pool, p: p, tel: tel, h: voiceRouter(h), loop: NewVoiceLoop(pool, tel)}
}

func (f voiceFixture) send(c *auth.Claims, dashcam int64, pcm []byte) *httptest.ResponseRecorder {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if pcm != nil {
		part, _ := form.CreateFormFile("audio", "voice.pcm")
		_, _ = part.Write(pcm)
	}
	_ = form.Close()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/dashcams/%d/voice", dashcam), &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), c)))
	return w
}

func (f voiceFixture) tick() {
	f.t.Helper()
	if err := f.loop.tick(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f voiceFixture) messages(tenant int64, status string) int {
	f.t.Helper()
	return dbCount(f.t, f.pool, tenant, `SELECT count(*) FROM dashcam_voice_messages WHERE status = '`+status+`'`)
}

func (f voiceFixture) cameraOf(fl fleet) int64 {
	return dbtest.QueryID(f.t, f.pool, fl.tenant, `SELECT id FROM dashcams`)
}

func TestRecordedVoiceIntegration(t *testing.T) {
	f := newVoiceFixture(t)
	a, b := newFleet(t, f.pool, "voice A"), newFleet(t, f.pool, "voice B")
	cam := f.cameraOf(a)
	rina := planner(a.tenant, "dispatch.incident.followUp")
	pcm := make([]byte, 16000)

	wantError(t, f.send(planner(a.tenant, "dispatch.incident.read"), cam, pcm), http.StatusForbidden, "FORBIDDEN", "")
	wantError(t, f.send(rina, f.cameraOf(b), pcm), http.StatusNotFound, "DASHCAM_NOT_FOUND", "")
	for _, bad := range [][]byte{nil, {}, make([]byte, 16001)} {
		wantError(t, f.send(rina, cam, bad), http.StatusBadRequest, "VOICE_INVALID", "audio")
	}
	for _, n := range []int{maxVoiceBytes + 2, 3 * maxVoiceBytes} {
		wantError(t, f.send(rina, cam, make([]byte, n)), http.StatusBadRequest, "VOICE_TOO_LONG", "audio")
	}
	for _, step := range []string{"upload", "queue"} {
		f.p.fail = step
		wantError(t, f.send(rina, cam, pcm), http.StatusBadGateway, "TELEMETRY_UNAVAILABLE", "")
		if n := dbCount(t, f.pool, a.tenant, `SELECT count(*) FROM dashcam_voice_messages`); n != 0 || len(f.p.packages) != 0 {
			t.Fatalf("%s failed, left %d messages and packages %v", step, n, f.p.packages)
		}
	}
	f.p.fail = ""

	w := f.send(rina, cam, make([]byte, maxVoiceBytes))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"job_id":"cj_1","status":"pending"}` {
		t.Fatalf("60 s: %d %s", w.Code, w.Body)
	}
	want := map[string]any{"kind": "voice_issue", "actor": fmt.Sprintf("fms:Rina Planner (company %d, rina)", a.tenant), "device_ids": []any{a.device}, "expires_in_minutes": 60.0, "voice_package_no": f.p.packages[0]}
	if !reflect.DeepEqual(f.p.jobs[0], want) {
		t.Errorf("delivery job %v, want %v", f.p.jobs[0], want)
	}
	if n := dbCount(t, f.pool, a.tenant, `SELECT count(*) FROM dashcam_voice_messages WHERE created_by_name = 'Rina Planner' AND slot = 35`); n != 1 {
		t.Error("the message is not stored with its sender")
	}
	wantError(t, f.send(rina, cam, pcm), http.StatusConflict, "VOICE_QUEUE_FULL", "")

	for _, s := range []string{"pending", "sending", "delivering"} {
		f.p.state["cj_1"] = s
		f.tick()
	}
	if len(f.p.jobs) != 1 {
		t.Fatalf("played before the camera had it: %v", f.p.jobs[1:])
	}
	f.p.state["cj_1"] = "done"
	f.tick()
	if len(f.p.jobs) != 2 || f.p.jobs[1]["kind"] != "voice_play" || f.p.jobs[1]["pcm_no"] != "035" || f.p.jobs[1]["expires_in_minutes"] != 60.0 || f.messages(a.tenant, "playing") != 1 {
		t.Fatalf("play job %v", f.p.jobs[1:])
	}
	f.tick()
	wantError(t, f.send(rina, cam, pcm), http.StatusConflict, "VOICE_QUEUE_FULL", "")
	f.p.state["cj_2"] = "done"
	f.tick()
	if f.messages(a.tenant, "done") != 1 || len(f.p.packages) != 0 || len(f.p.jobs) != 2 {
		t.Errorf("after playing: packages %v, jobs %v", f.p.packages, f.p.jobs)
	}

	job := 2
	for state, stored := range map[string]string{"failed": "failed", "expired": "expired", "gone": "failed"} {
		before := f.messages(a.tenant, stored)
		if w := f.send(rina, cam, pcm); w.Code != http.StatusOK {
			t.Fatalf("the slot was not freed: %d %s", w.Code, w.Body)
		}
		job++
		f.p.state[fmt.Sprintf("cj_%d", job)] = state
		f.tick()
		if f.messages(a.tenant, stored) != before+1 || len(f.p.packages) != 0 {
			t.Errorf("a delivery that is %s: packages %v", state, f.p.packages)
		}
	}
}

func TestVoiceSlotIsSharedByCompaniesIntegration(t *testing.T) {
	f := newVoiceFixture(t)
	a, b := newFleet(t, f.pool, "voice owner"), newFleet(t, f.pool, "voice demo")
	dbtest.Exec(t, f.pool, b.tenant, `UPDATE dashcams SET vss_device_id = $1, is_demo = true`, a.device)
	own, demo := planner(a.tenant, "dispatch.incident.followUp"), planner(b.tenant, "dispatch.incident.followUp")
	pcm := make([]byte, 1600)
	camA, camB := f.cameraOf(a), f.cameraOf(b)

	var wg sync.WaitGroup
	codes := make([]int, 10)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				codes[i] = f.send(own, camA, pcm).Code
			} else {
				codes[i] = f.send(demo, camB, pcm).Code
			}
		}()
	}
	wg.Wait()
	slices.Sort(codes)
	if codes[0] != http.StatusOK || codes[1] != http.StatusConflict || codes[9] != http.StatusConflict {
		t.Fatalf("ten sends at once to one camera: %v", codes)
	}
	seen := f.messages(a.tenant, "delivering") + f.messages(b.tenant, "delivering")
	if seen != 1 {
		t.Errorf("%d messages stored", seen)
	}
	if n := dbCount(t, f.pool, newFleet(t, f.pool, "voice stranger").tenant, `SELECT count(*) FROM dashcam_voice_messages`); n != 0 {
		t.Errorf("a third company sees %d messages", n)
	}
}

func TestVoicePlaysOnceWithTwoLoopsIntegration(t *testing.T) {
	f := newVoiceFixture(t)
	a := newFleet(t, f.pool, "voice loops")
	if w := f.send(planner(a.tenant, "dispatch.incident.followUp"), f.cameraOf(a), make([]byte, 1600)); w.Code != http.StatusOK {
		t.Fatalf("send: %d %s", w.Code, w.Body)
	}
	f.p.state["cj_1"] = "done"
	f.p.slow = 200 * time.Millisecond // so the loops overlap
	id := dbtest.QueryID(t, f.pool, a.tenant, `SELECT id FROM dashcam_voice_messages`)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := NewVoiceLoop(f.pool, f.tel).advance(context.Background(), a.tenant, id); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(f.p.jobs) != 2 {
		t.Errorf("queued %d play jobs, want 1", len(f.p.jobs)-1)
	}
}

func TestVoiceCleanupIntegration(t *testing.T) {
	f := newVoiceFixture(t)
	a := newFleet(t, f.pool, "voice cleanup")
	cam := f.cameraOf(a)
	add := func(slot int, status, age, job string) {
		dbtest.QueryID(t, f.pool, a.tenant, `INSERT INTO dashcam_voice_messages (tenant_id, dashcam_id, vss_device_id, slot, status, created_at, issue_job_id)
VALUES ($1, $2, $3, $4, $5, now() - $6::interval, NULLIF($7, '')) RETURNING id`, a.tenant, cam, a.device, slot, status, age, job)
	}
	add(1, "delivering", "6 minutes", "")
	add(2, "delivering", "4 minutes", "")
	add(3, "delivering", "6 minutes", "cj_9")
	add(4, "done", "31 days", "cj_8")
	add(5, "done", "29 days", "cj_7")
	f.tick()
	if n := dbCount(t, f.pool, a.tenant, `SELECT sum(slot) FROM dashcam_voice_messages`); n != 2+3+5 {
		t.Errorf("slots left add up to %d, want 2+3+5", n)
	}
	dbtest.Exec(t, f.pool, a.tenant, `DELETE FROM dashcams WHERE id = $1`, cam)
	if n := dbCount(t, f.pool, a.tenant, `SELECT count(*) FROM dashcam_voice_messages`); n != 0 {
		t.Errorf("removing the camera left %d messages", n)
	}
}

func attachAs(h *Handler, tenant int64, role string, truck int64, cam string, demo bool) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	h.Routes(r)
	req := httptest.NewRequest(http.MethodPost, "/v1/dashcams", strings.NewReader(fmt.Sprintf(`{"vehicle_id":%d,"vss_device_id":%q,"is_demo":%v}`, truck, cam, demo)))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{TenantID: tenant, Role: role})))
	return w
}

func TestLinkingSendsTheRecordingLengthIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a, b := newFleet(t, pool, "link recording"), newFleet(t, pool, "link recording other")
	fresh := fmt.Sprintf("FRESH-%d", a.tenant)
	var sent []string
	down := false
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode([]telemetry.Dashcam{{DeviceID: a.device}, {DeviceID: fresh}, {DeviceID: fresh + "-2"}})
			return
		}
		if down {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var j struct {
			Devices []string `json:"device_ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&j)
		sent = append(sent, j.Devices...)
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprintf(w, `{"job_id":"cj_%d"}`, len(sent))
	}))
	defer tel.Close()
	h := &Handler{pool: pool, tel: telemetry.NewClient(tel.URL, "", 5*time.Second)}
	link := func(role, cam string, demo bool) int {
		truck := dbtest.QueryID(t, pool, a.tenant, `INSERT INTO vehicles (tenant_id, license_plate) VALUES ($1, 'N ' || gen_random_uuid()) RETURNING id`, a.tenant)
		return attachAs(h, a.tenant, role, truck, cam, demo).Code
	}
	jobs := func() int {
		return dbCount(t, pool, a.tenant, fmt.Sprintf(`SELECT COALESCE(sum(cardinality(recording_job_ids)), 0) FROM company_sop_settings WHERE tenant_id = %d`, a.tenant))
	}

	if code := link(auth.RoleManager, fresh, false); code != http.StatusCreated || !reflect.DeepEqual(sent, []string{fresh}) || jobs() != 1 {
		t.Fatalf("a new camera: %d, sent to %v, %d jobs", code, sent, jobs())
	}
	if link(auth.RoleManager, fresh, false); len(sent) != 2 || jobs() != 2 {
		t.Errorf("moved to another truck: sent to %v", sent)
	}
	dbtest.Exec(t, pool, b.tenant, `UPDATE dashcams SET vss_device_id = $1`, a.device)
	if code := link(auth.RolePlatformAdmin, a.device, false); code != http.StatusCreated || len(sent) != 2 {
		t.Errorf("a camera another company has: %d, sent to %v", code, sent)
	}
	down = true
	if code := link(auth.RoleManager, fresh+"-2", false); code != http.StatusCreated || jobs() != 2 {
		t.Errorf("telemetry refuses: %d, want the link made", code)
	}
}
