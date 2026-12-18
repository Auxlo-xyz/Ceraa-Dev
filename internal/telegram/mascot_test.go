package telegram

import (
	"bytes"
	"encoding/json"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMascotPhotoIsDecodableJPEG(t *testing.T) {
	photo, err := mascotPhotoJPEG()
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(photo))
	if err != nil {
		t.Fatalf("the uploaded photo is not a decodable JPEG: %v", err)
	}
	if b := img.Bounds(); b.Dx() == 0 || b.Dy() == 0 {
		t.Fatalf("the mascot decoded to an empty image: %v", b)
	}
}

func TestEnsureBotProfilePhotoUploadsOnce(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())

	var calls atomic.Int32
	var photoField string
	var uploaded []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !strings.HasSuffix(r.URL.Path, "/setMyProfilePhoto") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
		}
		photoField = r.FormValue("photo")
		file, _, err := r.FormFile("mascot")
		if err != nil {
			t.Errorf("missing mascot file part: %v", err)
		} else {
			uploaded, _ = io.ReadAll(file)
			file.Close()
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer server.Close()
	previous := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = previous }()

	if err := ensureBotProfilePhoto("TOKEN"); err != nil {
		t.Fatal(err)
	}
	var photo struct {
		Type  string `json:"type"`
		Photo string `json:"photo"`
	}
	if err := json.Unmarshal([]byte(photoField), &photo); err != nil {
		t.Fatalf("the photo field is not JSON: %q", photoField)
	}
	if photo.Type != "static" || photo.Photo != "attach://mascot" {
		t.Fatalf("photo field = %+v, want the mascot attachment", photo)
	}
	if _, err := jpeg.Decode(bytes.NewReader(uploaded)); err != nil {
		t.Fatalf("the uploaded part is not a JPEG: %v", err)
	}

	// A second run with the same token and image must not hit the network.
	if err := ensureBotProfilePhoto("TOKEN"); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("uploads = %d, want 1", got)
	}

	// A rotated token is a new bot face and uploads again.
	if err := ensureBotProfilePhoto("OTHER"); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("uploads after a token change = %d, want 2", got)
	}
}

func TestEnsureBotNameSetsOncePerToken(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())

	var calls atomic.Int32
	var gotName string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !strings.HasSuffix(r.URL.Path, "/setMyName") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		var payload struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode body: %v", err)
		}
		gotName = payload.Name
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer server.Close()
	previous := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = previous }()

	if err := ensureBotName("TOKEN"); err != nil {
		t.Fatal(err)
	}
	if gotName != "Ceraa" {
		t.Fatalf("name = %q, want Ceraa", gotName)
	}
	// Same token and name: no second call.
	if err := ensureBotName("TOKEN"); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1", got)
	}
	// A rotated token is a new bot identity and sets the name again.
	if err := ensureBotName("OTHER"); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls after a token change = %d, want 2", got)
	}
}

func TestEnsureBotNameFailureKeepsNoMarker(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"description":"NAME_INVALID"}`))
	}))
	defer server.Close()
	previous := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = previous }()

	if err := ensureBotName("TOKEN"); err == nil {
		t.Fatal("a rejected name reported success")
	}
	if _, statErr := os.Stat(profileNameMarkerPath()); !os.IsNotExist(statErr) {
		t.Fatalf("a rejected name left a marker: %v", statErr)
	}
}

func TestEnsureBotProfilePhotoFailureKeepsNoMarker(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CERAA_HOME", home)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"description":"PHOTO_INVALID"}`))
	}))
	defer server.Close()
	previous := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = previous }()

	err := ensureBotProfilePhoto("TOKEN")
	if err == nil {
		t.Fatal("a rejected upload reported success")
	}
	if _, statErr := os.Stat(profilePhotoMarkerPath()); !os.IsNotExist(statErr) {
		t.Fatalf("a rejected upload left a marker: %v", statErr)
	}
}

func TestEnsureBotGroupSettingsKeepsPrivacyByDefault(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	t.Setenv("CERAA_GROUP_PRIVACY", "")
	var settingsCalls atomic.Int32
	var payload map[string]bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/setMySettings"):
			settingsCalls.Add(1)
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode body: %v", err)
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":777000,"username":"CeraaBot","can_read_all_group_messages":true,"can_join_groups":true}}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer server.Close()
	previous := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = previous }()

	if err := ensureBotGroupSettings("TOKEN"); err != nil {
		t.Fatal(err)
	}
	if _, forced := payload["can_read_all_group_messages"]; forced {
		t.Fatalf("payload = %v, privacy must be kept by default, not forced off", payload)
	}
	if !payload["can_join_groups"] {
		t.Fatalf("payload = %v, want join groups", payload)
	}
	if id := botSelf(); id.CanReadAllGroupMessages == nil || !*id.CanReadAllGroupMessages {
		t.Fatalf("identity privacy not verified: %+v", id)
	}
	if err := ensureBotGroupSettings("TOKEN"); err != nil {
		t.Fatal(err)
	}
	if got := settingsCalls.Load(); got != 1 {
		t.Fatalf("settings calls = %d, want 1", got)
	}
}

func TestEnsureBotGroupSettingsFailureKeepsNoMarker(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: method not found"}`))
	}))
	defer server.Close()
	previous := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = previous }()

	err := ensureBotGroupSettings("TOKEN")
	if err == nil {
		t.Fatal("a rejected settings call reported success")
	}
	if !strings.Contains(err.Error(), "BotFather /setprivacy") {
		t.Fatalf("error lacks manual route hint: %v", err)
	}
	if _, statErr := os.Stat(groupSettingsMarkerPath()); !os.IsNotExist(statErr) {
		t.Fatalf("a rejected settings call left a marker: %v", statErr)
	}
}
