package agy

import (
	"strings"

	"fleet/internal/adapter"
)

var (
	_ adapter.PromptDetector = (*agy)(nil)
	_ adapter.DialogDetector = (*agy)(nil)
	_ adapter.Loginer        = (*agy)(nil)
)

// screenLines is how many non-blank lines at the bottom of the screen a
// dialog or a sign-in step is looked for in.
const screenLines = 14

// What agy 1.6.6 draws while it waits on the user.
const (
	// trustQuestion is the folder trust dialog's question, and trustOption
	// the first of the answers under it.
	trustQuestion = "Do you trust the contents of this project?"
	trustOption   = "Yes, I trust this folder"
	// dialogKeys starts the key hints under every list to pick from:
	// permissions, questions, trust, sign-in, menus.
	dialogKeys = "↑/↓ Navigate"
	// subagentCard is in the card of a subagent's permission request,
	// above the prompt.
	subagentCard = "ctrl+k approve"
)

// DetectPrompt recognizes the folder trust dialog.
func (a *agy) DetectPrompt(screen string) (string, bool) {
	bottom := adapter.BottomLines(screen, screenLines)
	if adapter.LineStarting(bottom, trustQuestion) >= 0 && adapter.LineStarting(bottom, trustOption) >= 0 {
		return "Antigravity asks whether to trust this folder; answer in its terminal", true
	}
	return "", false
}

// DialogOpen implements adapter.DialogDetector.
func (a *agy) DialogOpen(screen string) bool {
	bottom := adapter.BottomLines(screen, screenLines)
	if adapter.LineStarting(bottom, dialogKeys) >= 0 {
		return true
	}
	for _, l := range bottom {
		if strings.HasPrefix(strings.TrimLeft(l, " ┃"), subagentCard) {
			return true
		}
	}
	return false
}

// DetectLogin implements adapter.Loginer: signed out, agy asks how to sign
// in, then shows the address of Google's sign-in page and takes the code
// that page shows, so a browser on any device completes it.
func (a *agy) DetectLogin(screen string) (adapter.Login, bool) {
	bottom := adapter.BottomLines(screen, screenLines)
	has := func(s string) bool { return adapter.LineStarting(bottom, s) >= 0 }
	switch {
	case has("After authenticating, copy the code"):
		return adapter.Login{
			Detail: "Sign in to Antigravity: open the page, then paste the code it shows",
			URL:    adapter.ScreenURL(strings.Split(screen, "\n"), "https://"),
			Paste:  true,
		}, true
	case has("Select login method"):
		return adapter.Login{Detail: "Antigravity asks how to sign in"}, true
	}
	return adapter.Login{}, false
}
