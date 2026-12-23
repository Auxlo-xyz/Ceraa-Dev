package telegram

import (
	"time"

	"ceraa/internal/logger"
	"ceraa/internal/miniapp"
)

// purgeNotice is how long the purge path waits for the tunnel to come back
// before giving up and reporting the failure.
//
// It outlasts the tunnel client's own retry budget plus one start, so the
// retries are never cut short by the caller's patience, and short enough that
// a wedged tunnel is reported rather than left to be discovered by tapping a
// button that was just made worse.
const purgeNotice = miniapp.TunnelStartWindow + 5*time.Second

// republishMiniAppAddress moves the button to an origin, quietly.
//
// This is the automatic half. The origin is stable, so it only changes when
// the identity behind it does, but Telegram caches the button per client and
// a phone can keep opening an address the server has already moved away from.
// There is no API to evict that cache and no way to shorten it from here, so
// the only honest thing left is to keep the button correct and stay quiet.
//
// It stays quiet on purpose. Announcing each move put a message in the chat
// on every restart and every repaired tunnel, and a chat that gets told about
// a URL it did not ask for reads as noise: the owner asked for a restart, not
// for a second link to compare against the first. The button is the surface
// the address belongs on, so that is the only surface it moves.
func republishMiniAppAddress(token string, origin string) {
	if err := setChatMenuButton(token, miniAppMenuButtonText, miniAppMenuURL(origin, true)); err != nil {
		logger.Warn("Mini App republish: menu button not updated: " + err.Error())
		return
	}
	noteMiniAppPublished(origin, true)
	logger.Info("Mini App republished at " + origin)
}

// handlePurge restarts the tunnel right now.
//
// The address does not change: closing disconnects the service while the
// identity and route persist, and starting again returns the same stable
// origin. What the purge buys is a tunnel that was wedged, stopped or
// answering nothing being torn down and brought back, plus a tap-time inline
// link in the chat. Telegram resolves an inline button's URL when the tap is
// made, not from a cached menu-button value, so that link opens the live
// surface even while a phone's menu button is still stale.
func handlePurge(token string, chatID int64, start func() (*miniapp.Server, error)) {
	server, err := start()
	if err != nil {
		logger.Warn("Mini App start: " + err.Error())
		send(token, chatID, "The Mini App is not available right now. Try again in a moment.")
		return
	}
	send(token, chatID, "Refreshing the Mini App connection...")
	previous := server.CloseTunnel()
	if previous != "" {
		logger.Info("Mini App purged tunnel at " + previous)
	}
	// The wait is bounded here rather than left to the caller's goroutine, so
	// the chat is always told one way or the other. A silent purge is the
	// thing this command exists to replace.
	type purgeResult struct {
		address string
		err     error
	}
	result := make(chan purgeResult, 1)
	go func() {
		address, startErr := server.StartTunnel()
		if startErr != nil {
			logger.Warn("Mini App tunnel unavailable after purge: " + startErr.Error())
		}
		result <- purgeResult{address: address, err: startErr}
	}()
	select {
	case got := <-result:
		if got.err != nil {
			send(token, chatID, "I could not get a Mini App address. The connection did not come up; try again in a moment.")
			return
		}
		address := got.address
		publishMiniAppAddress(token, chatID, address)
		// The inline button, which is the part that survives a stale menu
		// button. Sent as its own message so it is the thing a thumb lands on.
		sendMessageWithMarkup(token, chatID, "Mini App connection refreshed, same link. Tap to open:", purgeKeyboard(address))
		logger.Info("Mini App purged and republished at " + address)
	case <-time.After(purgeNotice):
		send(token, chatID, "The Mini App connection did not answer. Try again in a moment.")
	}
}

// purgeKeyboard is the inline web_app button carrying the stable address.
func purgeKeyboard(address string) map[string]any {
	return map[string]any{
		"inline_keyboard": [][]map[string]any{{
			{
				"text": "Open Ceraa",
				"web_app": map[string]any{
					"url": address,
				},
			},
		}},
	}
}
