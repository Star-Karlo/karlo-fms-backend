package docs_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/karlo/fms-backend/internal/alert"
	"github.com/karlo/fms-backend/internal/company"
	"github.com/karlo/fms-backend/internal/customreport"
	"github.com/karlo/fms-backend/internal/dashcam"
	"github.com/karlo/fms-backend/internal/document"
	"github.com/karlo/fms-backend/internal/insight"
	"github.com/karlo/fms-backend/internal/maintenance"
	"github.com/karlo/fms-backend/internal/platformadmin"
	"github.com/karlo/fms-backend/internal/retention"
	"github.com/karlo/fms-backend/internal/scorecard"
	"github.com/karlo/fms-backend/internal/telemetry"
	"github.com/karlo/fms-backend/internal/webhook"
)

// These answers were maps before they had a struct; clients depend on every key and on when error is left out.
func TestNamedResponsesKeepTheirJSON(t *testing.T) {
	for _, c := range []struct {
		got  any
		want string
	}{
		{alert.CheckAllResult{}, `{"checked":0}`},
		{company.LogoUpload{UploadURL: "u", ExpiresInSeconds: 900, RequiredHeaders: map[string]string{"Content-Type": "image/png"}},
			`{"upload_url":"u","expires_in_seconds":900,"required_headers":{"Content-Type":"image/png"}}`},
		{company.LogoURL{URL: "u", ExpiresInSeconds: 3600}, `{"url":"u","expires_in_seconds":3600}`},
		{customreport.TestScheduleResult{Status: "sent"}, `{"status":"sent"}`},
		{dashcam.AvailableDevice{Dashcam: telemetry.Dashcam{DeviceID: "d", DeviceName: "n", DeviceType: "t", Channels: 2, ChannelNames: "a,b", Online: true, AccessMode: 1}},
			`{"device_id":"d","device_name":"n","device_type":"t","channels":2,"channel_names":"a,b","online":true,"access_mode":1,"lat":null,"lon":null,"linked_to":""}`},
		{dashcam.ClipURL{URL: "u", ExpiresInSeconds: 600}, `{"url":"u","expires_in_seconds":600}`},
		{dashcam.LiveURL{URL: "u"}, `{"url":"u"}`},
		{dashcam.DownloadStarted{ClipID: 7, Status: "ready", Existing: true}, `{"job_id":"","clip_id":7,"status":"ready","existing":true}`},
		{dashcam.DownloadStarted{JobID: "j", ClipID: 7, Status: "pending"}, `{"job_id":"j","clip_id":7,"status":"pending","existing":false}`},
		{dashcam.DownloadStatus{Status: "done"}, `{"status":"done"}`},
		{dashcam.DownloadStatus{Status: "failed", Error: "e"}, `{"status":"failed","error":"e"}`},
		{document.DownloadURL{URL: "u", ExpiresInSeconds: 300}, `{"url":"u","expires_in_seconds":300}`},
		{insight.BatteryService{ScheduleID: 1, Created: true, VehicleID: 2, Component: "Battery", NextDueAt: "2026-12-30", BatteryV: 23.1, Severity: insight.SevWarning},
			`{"schedule_id":1,"created":true,"vehicle_id":2,"component":"Battery","next_due_at":"2026-12-30","battery_v":23.1,"severity":"warning","already_open":false}`},
		{maintenance.CreateResponse{ID: 5}, `{"id":5}`},
		{platformadmin.SyncRequested{Requested: true, Projections: 2}, `{"requested":true,"projections":2}`},
		{retention.RestoreStarted{Status: "started", Table: "alerts", From: "a", To: "b", Note: "n"}, `{"status":"started","table":"alerts","from":"a","to":"b","note":"n"}`},
		{scorecard.RecalculateResult{Status: "recalculated"}, `{"status":"recalculated"}`},
		{webhook.TestResult{Delivered: true, Status: 200}, `{"delivered":true,"status":200}`},
		{webhook.TestResult{Error: "e"}, `{"delivered":false,"status":0,"error":"e"}`},
	} {
		b, err := json.Marshal(c.got)
		if err != nil {
			t.Fatal(err)
		}
		var got, want any
		if json.Unmarshal(b, &got) != nil || json.Unmarshal([]byte(c.want), &want) != nil {
			t.Fatalf("%T: bad JSON: %s, want %s", c.got, b, c.want)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%T answers %s, want %s", c.got, b, c.want)
		}
	}
}
