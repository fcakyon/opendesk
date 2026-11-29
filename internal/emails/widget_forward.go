package emails

import (
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/useopendesk/opendesk/internal/mailer"
)

// MaxTranscriptMessages bounds how many messages one forwarded email renders.
const MaxTranscriptMessages = 200

// ChatMessage is one public message in a chat conversation.
type ChatMessage struct {
	Author      string
	Role        string // "visitor", "ai", or "team"
	Body        string
	Attachments []string
	CreatedAt   time.Time
}

func defaultTranscriptClock(now time.Time, loc *time.Location) (time.Time, *time.Location) {
	if loc == nil {
		loc = time.UTC
	}
	if now.IsZero() {
		now = time.Now()
	}
	return now, loc
}

func ticketThreadRef(s Site, id uuid.UUID) string {
	return "<ticket-" + id.String() + "@" + mailDomain(s) + ">"
}

func omittedTranscriptNotice(shown, omitted int) string {
	return fmt.Sprintf("Showing the latest %d messages (%d earlier messages omitted). Open the conversation to read the full history.", shown, omitted)
}

func entryPreviewText(e mailer.ChatEntry, limit int) string {
	if text := clip(strings.Join(e.Lines, " "), limit); text != "" {
		return text
	}
	if len(e.Attachments) > 0 {
		return clip("Attachment: "+strings.Join(e.Attachments, ", "), limit)
	}
	return ""
}

func lastTranscriptPreview(entries []mailer.ChatEntry) (int, mailer.ChatEntry, string) {
	for i := len(entries) - 1; i >= 0; i-- {
		if text := entryPreviewText(entries[i], SnippetRunes); text != "" {
			return i, entries[i], text
		}
	}
	return -1, mailer.ChatEntry{}, ""
}

func singleTranscriptPreheader(entries []mailer.ChatEntry) string {
	i, last, text := lastTranscriptPreview(entries)
	if i < 0 {
		return ""
	}
	return clip(or(last.Author, roleAuthorFallback(last.Role))+": "+text, SnippetRunes)
}

// FormatTranscript converts chronological chat messages into mailer entries, keeping the
// newest MaxTranscriptMessages when a conversation exceeds the limit.
func FormatTranscript(msgs []ChatMessage, now time.Time, loc *time.Location, clock string) ([]mailer.ChatEntry, int) {
	now, loc = defaultTranscriptClock(now, loc)
	omitted := 0
	if len(msgs) > MaxTranscriptMessages {
		omitted = len(msgs) - MaxTranscriptMessages
		msgs = msgs[omitted:]
	}
	entries := make([]mailer.ChatEntry, 0, len(msgs))
	for _, m := range msgs {
		entries = append(entries, mailer.ChatEntry{
			Author:      or(strings.TrimSpace(m.Author), roleAuthorFallback(m.Role)),
			Role:        m.Role,
			Time:        when(m.CreatedAt, now, loc, clock),
			Lines:       splitMessageLines(m.Body),
			Attachments: slices.Clone(m.Attachments),
		})
	}
	return entries, omitted
}

func roleAuthorFallback(role string) string {
	switch role {
	case "ai":
		return "AI"
	case "team":
		return "Team"
	default:
		return "Visitor"
	}
}

func splitMessageLines(body string) []string {
	var lines []string
	for raw := range strings.SplitSeq(strings.ReplaceAll(body, "\r", "\n"), "\n") {
		if line := strings.TrimSpace(raw); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// WidgetForwardData holds the full conversation context for a forwarded widget chat email.
type WidgetForwardData struct {
	WorkspaceID   uuid.UUID
	TicketID      uuid.UUID
	TicketNumber  int64
	TicketSubject string
	Brand         string
	VisitorName   string
	VisitorEmail  string
	PageURL       string
	HandedOff     bool
	Messages      []ChatMessage
	Omitted       int
	Location      *time.Location
	Now           time.Time
}

// WidgetForward builds a forwarded widget conversation email showing the full chat history.
func WidgetForward(s Site, d WidgetForwardData) mailer.Mail {
	brand := strings.TrimSpace(d.Brand)
	visitorEmail := strings.TrimSpace(d.VisitorEmail)
	prefix := or(brand, "Chat")
	subj := clip(d.TicketSubject, 70)
	var subject string
	switch {
	case d.TicketNumber > 0 && subj != "":
		subject = fmt.Sprintf("%s #%d: %s", prefix, d.TicketNumber, subj)
	case d.TicketNumber > 0:
		subject = fmt.Sprintf("%s #%d", prefix, d.TicketNumber)
	default:
		subject = "New message for " + prefix
	}
	subject = mailer.HeaderSafe(subject)

	latestRole := ""
	if len(d.Messages) > 0 {
		latestRole = d.Messages[len(d.Messages)-1].Role
	}
	ref := ""
	if d.TicketNumber > 0 {
		ref = fmt.Sprintf(" #%d", d.TicketNumber)
	}
	var status, heading string
	switch {
	case d.HandedOff:
		status = "Handed off to team"
		heading = "Chat" + ref + " handed off to team"
	case latestRole == "ai":
		status = "AI replied"
		heading = "AI replied on chat" + ref
	case latestRole == "team":
		status = "Team replied"
		heading = "Update on chat" + ref
	default:
		status = "Waiting for reply"
		heading = "New message on chat" + ref
	}

	facts := []mailer.Fact{{Label: "Visitor", Value: or(strings.TrimSpace(d.VisitorName), "Visitor")}}
	if visitorEmail != "" {
		facts = append(facts, mailer.Fact{Label: "Visitor email", Value: visitorEmail})
	}
	facts = append(facts, mailer.Fact{Label: "Status", Value: status})
	if d.PageURL != "" {
		facts = append(facts, mailer.Fact{Label: "Page", Value: d.PageURL})
	}

	entries, sliceOmitted := FormatTranscript(d.Messages, d.Now, d.Location, "")
	omitted := max(d.Omitted, sliceOmitted)
	var intro []string
	if omitted > 0 && len(entries) > 0 {
		intro = []string{omittedTranscriptNotice(len(entries), omitted)}
	}
	var outro []string
	if slices.ContainsFunc(d.Messages, func(m ChatMessage) bool { return len(m.Attachments) > 0 }) {
		outro = []string{"Attachments are available in the conversation."}
	}
	var btn *mailer.Button
	if d.TicketID != uuid.Nil {
		btn = &mailer.Button{Label: "Open conversation", URL: s.App("/inbox/all/"+d.TicketID.String(), "ws", d.WorkspaceID.String())}
	}

	out := s.build(mailer.Email{
		Subject:    subject,
		Preheader:  forwardPreheader(entries, heading),
		Eyebrow:    brand,
		Heading:    heading,
		Intro:      intro,
		Facts:      facts,
		Transcript: entries,
		Button:     btn,
		Outro:      outro,
		Footer: mailer.Footer{
			Reason:  "You receive chat transcripts forwarded from this widget.",
			Contact: s.Contact,
		},
	})
	out.Headers = map[string]string{}
	if d.TicketID != uuid.Nil {
		out.Headers["References"] = ticketThreadRef(s, d.TicketID)
	}
	if visitorEmail != "" {
		if addr, err := mail.ParseAddress(visitorEmail); err == nil && addr.Address != "" {
			out.Headers["Reply-To"] = mailer.HeaderSafe(addr.Address)
		}
	}
	return out
}

func forwardPreheader(entries []mailer.ChatEntry, fallback string) string {
	lastIdx, last, lastText := lastTranscriptPreview(entries)
	if lastIdx < 0 {
		return fallback
	}
	if last.Role == "ai" {
		for i := lastIdx - 1; i >= 0; i-- {
			if entries[i].Role != "visitor" {
				continue
			}
			if vText := entryPreviewText(entries[i], 80); vText != "" {
				return clip(entries[i].Author+": "+vText+" | "+last.Author+": "+clip(lastText, 100), SnippetRunes)
			}
		}
	}
	return clip(last.Author+": "+lastText, SnippetRunes)
}
