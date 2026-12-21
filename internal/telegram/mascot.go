package telegram

import (
	"bytes"
	"ceraa/internal/envs"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ceraa/internal/httppool"
	"ceraa/internal/logger"
	"ceraa/internal/paths"
)

// The mascot ships inside the binary so a fresh install has the bot's face
// without a download step.
//
//go:embed assets/ceraa-mascot.png
var mascotPNG []byte

// Bot API profile photos are JPEG and the mascot is a PNG, so it is re-encoded
// once per process rather than on every deployment.
var (
	mascotOnce sync.Once
	mascotJPEG []byte
	mascotErr  error
)

func mascotPhotoJPEG() ([]byte, error) {
	mascotOnce.Do(func() {
		img, _, err := image.Decode(bytes.NewReader(mascotPNG))
		if err != nil {
			mascotErr = fmt.Errorf("decode mascot: %w", err)
			return
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
			mascotErr = fmt.Errorf("encode mascot: %w", err)
			return
		}
		mascotJPEG = buf.Bytes()
	})
	return mascotJPEG, mascotErr
}

// profilePhotoMarker records which token already got which photo. It is a
// fingerprint, never the token itself: a restart with the same token and the
// same mascot skips the upload, while a rotated token or an updated image
// uploads again. An owner who deliberately replaced the photo keeps it, since
// nothing re-sets it once the marker matches.
func profilePhotoMarkerPath() string {
	return filepath.Join(paths.DataDir(), "bot-profile-photo")
}

func photoFingerprint(token string, photo []byte) string {
	tokenSum := sha256.Sum256([]byte(token))
	photoSum := sha256.Sum256(photo)
	return hex.EncodeToString(tokenSum[:]) + " " + hex.EncodeToString(photoSum[:])
}

// ensureBotProfilePhoto sets the mascot as the bot's profile photo once per
// token and image. It is best effort: a bot that cannot update its face is
// still a working bot, so the error is for the log and never fatal.
// botDisplayName is the name Telegram shows above the chat input and in the
// panel a stranger sees before /start. Forced so a fresh bot never introduces
// itself by its placeholder handle.
const botDisplayName = "Ceraa"

func profileNameMarkerPath() string {
	return filepath.Join(paths.DataDir(), "bot-profile-name")
}

// ensureBotName sets the bot's display name once per token and name. It is the
// same fingerprint-marker contract as the profile photo: a restart with the
// same token skips the call, a rotated token or a renamed bot sets it again,
// and an owner who deliberately chose another name keeps it once the marker
// matches. Best effort: a bot that cannot rename itself is still a working
// bot, so the error is for the log and never fatal.
func ensureBotName(token string) error {
	if token == "" {
		return nil
	}
	marker := profileNameMarkerPath()
	tokenSum := sha256.Sum256([]byte(token))
	fingerprint := hex.EncodeToString(tokenSum[:]) + " " + botDisplayName
	if previous, err := os.ReadFile(marker); err == nil && string(previous) == fingerprint {
		return nil
	}
	body, err := json.Marshal(map[string]string{"name": botDisplayName})
	if err != nil {
		return err
	}
	resp, err := doTelegramPost(api("setMyName", token), body)
	if err != nil {
		// The URL carries the token, and net/http puts it in its error text,
		// so the underlying error is deliberately not wrapped here.
		return fmt.Errorf("set bot name: Telegram unreachable")
	}
	if resp == nil {
		return fmt.Errorf("setMyName returned no response")
	}
	defer resp.Body.Close()
	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&result)
	if resp.StatusCode >= 300 || !result.OK {
		return fmt.Errorf("Telegram rejected the bot name (%d): %s", resp.StatusCode, result.Description)
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	return os.WriteFile(marker, []byte(fingerprint), 0o600)
}

func groupSettingsMarkerPath() string {
	return filepath.Join(paths.DataDir(), "bot-group-settings")
}

// groupPrivacyOffRequested reports the owner's explicit opt-in to turning
// Telegram privacy mode off, CERAA_GROUP_PRIVACY=off. Anything else,
// including unset, keeps privacy mode as the owner left it in BotFather.
func groupPrivacyOffRequested() bool {
	return strings.EqualFold(strings.TrimSpace(envs.Raw("CERAA_GROUP_PRIVACY")), "off")
}

// ensureBotGroupSettings allows group joins once per token and privacy
// choice, through Bot API 10.5 setMySettings. Privacy mode is the owner's
// decision, not provisioning's: it used to be forced off here, which
// silently widened what Telegram delivers to the bot in every group.
// Mention, reply, and command addressing all work with privacy on, so
// groups function without it; only answer-all needs every message, and
// that is the owner setting CERAA_GROUP_PRIVACY=off (or BotFather
// /setprivacy Disable) and re-adding the bot. An install whose privacy
// is already off keeps it off: nothing here turns it back on either.
// Same fingerprint-marker contract as name and photo, best effort:
// failure is for the log, never fatal, and the hint names the manual
// route. The fingerprint carries the privacy choice, so changing the
// setting re-applies once.
func ensureBotGroupSettings(token string) error {
	if token == "" {
		return nil
	}
	privacyOff := groupPrivacyOffRequested()
	marker := groupSettingsMarkerPath()
	tokenSum := sha256.Sum256([]byte(token))
	mode := "privacy-kept join-groups"
	if privacyOff {
		mode = "privacy-off join-groups"
	}
	fingerprint := hex.EncodeToString(tokenSum[:]) + " " + mode
	if previous, err := os.ReadFile(marker); err == nil && string(previous) == fingerprint {
		return nil
	}
	settings := map[string]bool{"can_join_groups": true}
	if privacyOff {
		settings["can_read_all_group_messages"] = true
	}
	body, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	resp, err := doTelegramPost(api("setMySettings", token), body)
	if err != nil {
		return fmt.Errorf("set group settings: Telegram unreachable (manual route: BotFather /setprivacy, then re-add the bot to each group)")
	}
	if resp == nil {
		return fmt.Errorf("setMySettings returned no response (manual route: BotFather /setprivacy, then re-add the bot to each group)")
	}
	defer resp.Body.Close()
	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&result)
	if resp.StatusCode >= 300 || !result.OK {
		return fmt.Errorf("Telegram rejected group settings (%d): %s (manual route: BotFather /setprivacy, then re-add the bot to each group)", resp.StatusCode, result.Description)
	}
	// Verify through getMe and refresh the cached identity, so the welcome
	// copy and logs carry the real privacy state.
	if id, err := fetchBotIdentity(token); err == nil {
		setBotIdentity(id)
		switch {
		case id.CanReadAllGroupMessages != nil && *id.CanReadAllGroupMessages:
			logger.Info("telegram: privacy mode off, group messages will be delivered")
		case privacyOff:
			logger.Warn("telegram: setMySettings accepted but getMe still reports privacy mode on; re-add the bot to groups, or use BotFather /setprivacy Disable")
		default:
			logger.Info("telegram: privacy mode kept as configured; mention, reply, or command addressing reaches the bot in groups")
		}
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	return os.WriteFile(marker, []byte(fingerprint), 0o600)
}

func ensureBotProfilePhoto(token string) error {
	if token == "" {
		return nil
	}
	photo, err := mascotPhotoJPEG()
	if err != nil {
		return err
	}
	marker := profilePhotoMarkerPath()
	fingerprint := photoFingerprint(token, photo)
	if previous, err := os.ReadFile(marker); err == nil && string(previous) == fingerprint {
		return nil
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	// Objects in multipart are sent as JSON strings, and the file itself is a
	// separate part the JSON points at with attach://.
	if err := writer.WriteField("photo", `{"type":"static","photo":"attach://mascot"}`); err != nil {
		return fmt.Errorf("prepare profile photo: %w", err)
	}
	part, err := writer.CreateFormFile("mascot", "ceraa-mascot.jpg")
	if err != nil {
		return fmt.Errorf("prepare profile photo: %w", err)
	}
	if _, err := part.Write(photo); err != nil {
		return fmt.Errorf("prepare profile photo: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("prepare profile photo: %w", err)
	}

	request, err := http.NewRequest(http.MethodPost, api("setMyProfilePhoto", token), &body)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response, err := httppool.With(30 * time.Second).Do(request)
	if err != nil {
		// The URL carries the token, and net/http puts it in its error text,
		// so the underlying error is deliberately not wrapped here.
		return fmt.Errorf("upload profile photo: Telegram unreachable")
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(raw, &result)
	if response.StatusCode >= 300 || !result.OK {
		return fmt.Errorf("Telegram rejected the profile photo (%d): %s", response.StatusCode, result.Description)
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	return os.WriteFile(marker, []byte(fingerprint), 0o600)
}
