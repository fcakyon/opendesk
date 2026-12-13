package mailer

import (
	"strings"
	"testing"
)

func TestRenderEscapes(t *testing.T) {
	html, text := Render(Email{
		Subject: "Hi", Heading: `<script>alert(1)</script>`,
		Intro:  []string{`Tom & "Jerry"`},
		Ticket: &TicketCard{Ref: "#1", Subject: `<img src=x onerror=alert(1)>`, Snippet: "<b>bold</b>"},
		Items:  []Item{{Title: "x", URL: "javascript:alert(1)", Tone: `red;background:url(x)`}},
		Button: &Button{Label: "Go", URL: "https://app.example/a?b=1&c=2"},
		Footer: Footer{Reason: "Because", Links: []Link{{Label: "Bad", URL: "data:text/html,hi"}}, Contact: "team@opendesk.sh"},
	})
	for _, bad := range []string{"<script>", "<img src=x", "<b>bold</b>", "javascript:", "data:text/html", "url(x)"} {
		if strings.Contains(html, bad) {
			t.Errorf("html contains %q", bad)
		}
	}
	for _, want := range []string{"&lt;script&gt;", "&lt;b&gt;bold&lt;/b&gt;", `href="https://app.example/a?b=1&amp;c=2"`, "<!--[if mso]>", "prefers-color-scheme:dark", "mailto:team@opendesk.sh"} {
		if !strings.Contains(html, want) {
			t.Errorf("html lacks %q", want)
		}
	}
	if !strings.Contains(text, "Go: https://app.example/a?b=1&c=2") || strings.Contains(text, "javascript:") || !strings.Contains(text, "team@opendesk.sh") {
		t.Errorf("text:\n%s", text)
	}
}

func TestSender(t *testing.T) {
	head, _, _ := strings.Cut(Build("opendesk <team@opendesk.sh>", Mail{To: "a@example.com", Subject: "s", FromName: "Sam replied\r\nBcc: x@example.com"}), "\r\n\r\n")
	if !strings.Contains(head, "From: \"Sam replied Bcc: x@example.com\" <team@opendesk.sh>\r\n") || strings.Contains(head, "\r\nBcc:") {
		t.Errorf("sender name:\n%s", head)
	}
	if got := Sender("opendesk <team@opendesk.sh>", Mail{}); got != "opendesk <team@opendesk.sh>" {
		t.Errorf("default sender: %q", got)
	}
}

func TestBuildHeaders(t *testing.T) {
	msg := Build("opendesk <team@opendesk.sh>", Mail{To: "a@example.com", Subject: "Hello\r\nBcc: evil@example.com", Text: "t", HTML: "h",
		Headers: map[string]string{"Reply-To": "visitor@example.com", "List-Unsubscribe": "<https://api.example/u?token=x>", "List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
			"References": "<ticket-1@app.example>\r\nBcc: evil@example.com", "X-Not-Allowed": "nope"}})
	head, _, _ := strings.Cut(msg, "\r\n\r\n")
	if strings.Contains(head, "\r\nBcc:") || strings.Contains(head, "X-Not-Allowed") {
		t.Fatalf("header injection:\n%s", head)
	}
	for _, want := range []string{"Reply-To: visitor@example.com", "List-Unsubscribe: <https://api.example/u?token=x>", "List-Unsubscribe-Post: List-Unsubscribe=One-Click", "References: <ticket-1@app.example> Bcc: evil@example.com"} {
		if !strings.Contains(head, want) {
			t.Errorf("missing %q in\n%s", want, head)
		}
	}
}

func TestRenderTranscript(t *testing.T) {
	html, text := Render(Email{
		Subject: "MuviSafe #7: Audio sync",
		Heading: "AI replied on chat #7",
		Transcript: []ChatEntry{
			{
				Author:      "Dana",
				Role:        "visitor",
				Time:        "14:01",
				Lines:       []string{"Line one", `<script>alert(1)</script>`},
				Attachments: []string{"shot.png"},
			},
			{
				Author: "MuviSafe Assistant (AI)",
				Role:   "ai",
				Time:   "14:02",
				Lines:  []string{"Please try reloading."},
			},
			{
				Author: "Agent",
				Role:   "team",
				Time:   "14:05",
				Lines:  []string{"Taking a look."},
			},
			{
				Author: "Relay",
				Role:   "other",
				Lines:  []string{"Note without time."},
			},
		},
	})
	if strings.Contains(html, "<script>") {
		t.Fatalf("html failed to escape transcript line:\n%s", html)
	}
	for _, want := range []string{
		"Conversation",
		"background:#14B8A6",
		"background:#8B5CF6",
		"background:#3B82F6",
		"background:#8A8A8A",
		"Dana",
		"Line one",
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		"Attachment: shot.png",
		"MuviSafe Assistant (AI)",
		"Please try reloading.",
		"Agent",
		"Taking a look.",
		"Relay",
		"Note without time.",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("html missing %q", want)
		}
	}
	for _, want := range []string{
		"CONVERSATION",
		"Dana (14:01)",
		"Line one",
		"<script>alert(1)</script>",
		"[Attachment: shot.png]",
		"MuviSafe Assistant (AI) (14:02)",
		"Please try reloading.",
		"Agent (14:05)",
		"Taking a look.",
		"Relay\nNote without time.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text missing %q\n%s", want, text)
		}
	}
	if strings.Contains(text, "Relay ()") {
		t.Fatalf("empty time rendered parentheses:\n%s", text)
	}
}
