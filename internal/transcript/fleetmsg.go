package transcript

import (
	"html"
	"regexp"
	"strconv"
	"strings"
)

// FleetMessage is a message one agent sends another through fleet (the
// daemon's message bus), as the daemon types it into the receiver's
// session: the text in a <fleet-message> tag that says who sent it, then
// a line for the model on what to do with it. Every adapter's parser
// turns it back into an entry (FleetEntry), so the chat shows it as a
// message from the sender, and the daemon finds the receiver's answer
// after it.
type FleetMessage struct {
	// ID is the message's id; for a reply, ReplyTo is the id of the
	// message it answers.
	ID, ReplyTo string
	// From is the sending agent's name, "" for a person; Folder where it
	// works.
	From, Folder string
	// Machine is the fleet machine From works on, when that is another
	// one than the receiver's.
	Machine string
	Text    string
	// Task is set for a message from the fleet's board (From names it): the
	// thread it is about.
	Task uint32
	// NoReply: the sender wants no reply.
	NoReply bool
	// Failed marks a reply that says the message failed (Text says why).
	Failed bool
}

const fleetTag = "fleet-message"

// String is the text typed into the receiver's session.
func (m FleetMessage) String() string {
	var b strings.Builder
	b.WriteString("<" + fleetTag)
	attr := func(k, v string) {
		if v != "" {
			b.WriteString(" " + k + `="` + html.EscapeString(v) + `"`)
		}
	}
	attr("id", m.ID)
	attr("reply-to", m.ReplyTo)
	attr("from", m.From)
	attr("folder", m.Folder)
	attr("machine", m.Machine)
	if m.Task != 0 {
		attr("task", strconv.FormatUint(uint64(m.Task), 10))
	}
	if m.NoReply {
		attr("no-reply", "true")
	}
	if m.Failed {
		attr("failed", "true")
	}
	b.WriteString(">\n" + strings.TrimSpace(m.Text) + "\n</" + fleetTag + ">\n")
	b.WriteString(m.note())
	return b.String()
}

// note tells the model what the message is and what becomes of its answer.
func (m FleetMessage) note() string {
	to := m.From
	if m.Machine != "" {
		to = "--machine " + m.Machine + " " + m.From
	}
	write := `To write to it, run: fleet msg ` + to + ` "<text>"`
	switch {
	case m.Task != 0:
		n := strconv.FormatUint(uint64(m.Task), 10)
		return "This message comes from the fleet's board. Nothing you answer now goes back to it: write to its thread with " +
			`fleet board reply ` + n + ` "<text>" if someone waits for an answer. fleet board read ` + n + " shows the whole thread."
	case m.ReplyTo != "" && m.Failed:
		return "Your fleet message " + m.ReplyTo + " to " + m.From + " got no answer: see above."
	case m.ReplyTo != "":
		return "This is " + m.From + "'s answer to your fleet message " + m.ReplyTo + ". Nothing you answer now goes back to it. " + write
	case m.From == "":
		return "This message came through fleet's command line. When you end this turn, your last answer goes back as the reply."
	}
	who := "This message is from " + m.From + ", a fleet agent"
	if m.Machine != "" {
		who += " on the machine " + m.Machine
	}
	if m.Folder != "" {
		who += " working in " + m.Folder
	}
	if m.NoReply {
		return who + ". It wants no reply. " + write
	}
	return who + ". Do what it asks. When you end this turn, your last answer goes back to " + m.From +
		" as the reply, so make that answer complete on its own. " + write
}

var (
	fleetStart = regexp.MustCompile(`^<` + fleetTag + `((?:\s+[\w-]+="[^"]*")*)\s*>`)
	fleetAttr  = regexp.MustCompile(`([\w-]+)="([^"]*)"`)
)

// ParseFleetMessage reads a FleetMessage back from the text a transcript
// records for it, which must start with its tag.
func ParseFleetMessage(s string) (FleetMessage, bool) {
	s = strings.TrimSpace(s)
	open := fleetStart.FindStringSubmatch(s)
	if open == nil {
		return FleetMessage{}, false
	}
	// The note after the tag never holds the closing tag; the text might.
	body := s[len(open[0]):]
	end := strings.LastIndex(body, "</"+fleetTag+">")
	if end < 0 {
		return FleetMessage{}, false
	}
	m := FleetMessage{Text: strings.TrimSpace(body[:end])}
	for _, a := range fleetAttr.FindAllStringSubmatch(open[1], -1) {
		v := html.UnescapeString(a[2])
		switch a[1] {
		case "id":
			m.ID = v
		case "reply-to":
			m.ReplyTo = v
		case "from":
			m.From = v
		case "folder":
			m.Folder = v
		case "machine":
			m.Machine = v
		case "task":
			n, _ := strconv.ParseUint(v, 10, 32)
			m.Task = uint32(n)
		case "no-reply":
			m.NoReply = v == "true"
		case "failed":
			m.Failed = v == "true"
		}
	}
	return m, true
}

// Sender names who sent the message: From, with its machine when that is
// another one.
func (m FleetMessage) Sender() string {
	if m.Machine == "" || m.From == "" {
		return m.From
	}
	return m.From + " on " + m.Machine
}

// FleetEntry maps the text of a user turn that is a fleet message: a
// Message from the sending agent (ID the message's id, or for a reply the
// id of the message it answers, with Text "Reply" or "Failed"), or a User
// entry for one a person sent.
func FleetEntry(s string) (Entry, bool) {
	m, ok := ParseFleetMessage(s)
	if !ok {
		return Entry{}, false
	}
	text := Clip(m.Text, MaxText)
	if m.From == "" {
		return Entry{Kind: User, ID: m.ID, Text: text}, true
	}
	e := Entry{Kind: Message, ID: m.ID, Name: m.Sender(), Output: Clip(m.Text, MaxOutput)}
	switch {
	case m.ReplyTo != "" && m.Failed:
		e.ID, e.Text, e.Error = m.ReplyTo, "Failed", true
	case m.ReplyTo != "":
		e.ID, e.Text = m.ReplyTo, "Reply"
	}
	return e, true
}
