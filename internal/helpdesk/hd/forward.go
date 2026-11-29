package hd

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/useopendesk/opendesk/internal/config"
	"github.com/useopendesk/opendesk/internal/db"
	"github.com/useopendesk/opendesk/internal/domain"
	"github.com/useopendesk/opendesk/internal/emails"
	"github.com/useopendesk/opendesk/internal/jobs"
)

// HandleVisitorChatMessage loads workspace AI settings once and either queues the widget
// AI answer job when the bot will handle the turn, or forwards immediately if forward_email is set.
func HandleVisitorChatMessage(ctx context.Context, tx pgx.Tx, jc domain.Jobs, cfg *config.Config, wid, tid, mid uuid.UUID, pageURL string) error {
	aiEligible := false
	if jc != nil && cfg != nil && cfg.AIEnabled() {
		s, err := LoadSettings(ctx, tx, wid)
		if err != nil {
			return err
		}
		if a := s.AI(); a.Enabled && a.WidgetAnswers {
			aiEligible = true
		}
	}
	var canAnswer, hasForward bool
	err := tx.QueryRow(ctx, `SELECT $3 AND t.channel = 'chat' AND NOT t.spam AND t.assignee_id IS NULL
		AND t.status NOT IN ('solved', 'closed')
		AND NOT COALESCE(t.custom->>'ai_handoff' = 'true', false)
		AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.workspace_id = t.workspace_id AND m.ticket_id = t.id
			AND m.author_type = 'user' AND m.kind = 'reply' AND m.deleted_at IS NULL),
		COALESCE(g.settings->>'forward_email', '') <> ''
		FROM tickets t
		LEFT JOIN widgets g ON g.id = t.widget_id AND g.workspace_id = t.workspace_id
		WHERE t.workspace_id = $1 AND t.id = $2 AND t.deleted_at IS NULL`, wid, tid, aiEligible).
		Scan(&canAnswer, &hasForward)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if canAnswer {
		return queueAIWidgetAnswerJob(ctx, tx, jc, wid, tid, mid, pageURL)
	}
	if hasForward {
		return EnqueueWidgetForward(ctx, tx, jc, cfg, wid, tid)
	}
	return nil
}

// LoadChatTranscript loads up to maxMessages of a chat ticket's public replies in
// chronological order and reports how many earlier messages were omitted.
func LoadChatTranscript(ctx context.Context, q db.Querier, wid, tid uuid.UUID, visitorName string, maxMessages int) ([]emails.ChatMessage, int, error) {
	if maxMessages <= 0 {
		maxMessages = emails.MaxTranscriptMessages
	}
	rows, err := q.Query(ctx, `SELECT sub.direction, sub.ai, sub.from_name, sub.body_text, sub.body_html, sub.created_at,
		COALESCE(c.name, ''), COALESCE(bt.name, ''), COALESCE(u.name, ''),
		COALESCE((SELECT array_agg(a.filename ORDER BY a.created_at) FROM attachments a
			WHERE a.workspace_id = sub.workspace_id AND a.message_id = sub.id AND a.filename <> ''), '{}'),
		sub.total_count
		FROM (
			SELECT m.id, m.direction, m.ai, m.from_name, m.body_text, m.body_html, m.created_at,
				m.author_contact_id, m.bot_id, m.author_user_id, m.workspace_id,
				count(*) OVER() AS total_count
			FROM messages m
			WHERE m.workspace_id = $1 AND m.ticket_id = $2
				AND m.kind = 'reply' AND NOT `+domain.HiddenMessageSQL+`
			ORDER BY m.created_at DESC, m.id DESC
			LIMIT $3
		) sub
		LEFT JOIN contacts c ON c.id = sub.author_contact_id AND c.workspace_id = sub.workspace_id
		LEFT JOIN bots bt ON bt.id = sub.bot_id AND bt.workspace_id = sub.workspace_id
		LEFT JOIN users u ON u.id = sub.author_user_id
		ORDER BY sub.created_at ASC, sub.id ASC`, wid, tid, maxMessages)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var out []emails.ChatMessage
	var total int
	for rows.Next() {
		var direction, fromName, bodyText, bodyHTML, contactName, botName, userName string
		var ai bool
		var createdAt time.Time
		var atts []string
		if err := rows.Scan(&direction, &ai, &fromName, &bodyText, &bodyHTML, &createdAt,
			&contactName, &botName, &userName, &atts, &total); err != nil {
			return nil, 0, err
		}
		var role, author string
		switch {
		case direction == "inbound":
			role = "visitor"
			author = firstTrimmed(contactName, visitorName)
		case ai:
			role = "ai"
			author = firstTrimmed(botName, fromName)
			if author != "" && !strings.HasSuffix(author, "(AI)") {
				author += " (AI)"
			}
		default:
			role = "team"
			author = firstTrimmed(userName, fromName)
		}
		body := bodyText
		if strings.TrimSpace(body) == "" && bodyHTML != "" {
			body = HTMLToText(bodyHTML)
		}
		out = append(out, emails.ChatMessage{
			Author:      author,
			Role:        role,
			Body:        body,
			Attachments: atts,
			CreatedAt:   createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, max(total-len(out), 0), nil
}

func firstTrimmed(candidates ...string) string {
	for _, s := range candidates {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// EnqueueWidgetForward queues a full-transcript email to the ticket widget's configured
// forward_email recipient, if any, inside tx.
func EnqueueWidgetForward(ctx context.Context, tx pgx.Tx, jc domain.Jobs, cfg *config.Config, wid, tid uuid.UUID) error {
	if jc == nil || cfg == nil {
		return nil
	}
	var number int64
	var subject, pageURL, recipient, brand, visitorName, visitorEmail, timezone string
	var handedOff bool
	err := tx.QueryRow(ctx, `SELECT t.number, t.subject, t.page_url, COALESCE(t.custom->>'ai_handoff' = 'true', false),
		COALESCE(g.settings->>'forward_email', ''), COALESCE(b.name, ''), COALESCE(c.name, ''), COALESCE(c.email::text, ''),
		COALESCE(w.settings->>'timezone', '')
		FROM tickets t
		JOIN workspaces w ON w.id = t.workspace_id
		LEFT JOIN contacts c ON c.id = t.contact_id AND c.workspace_id = t.workspace_id
		LEFT JOIN widgets g ON g.id = t.widget_id AND g.workspace_id = t.workspace_id
		LEFT JOIN brands b ON b.id = g.brand_id AND b.workspace_id = t.workspace_id
		WHERE t.workspace_id = $1 AND t.id = $2 AND t.deleted_at IS NULL`, wid, tid).
		Scan(&number, &subject, &pageURL, &handedOff, &recipient, &brand, &visitorName, &visitorEmail, &timezone)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil || recipient == "" {
		return err
	}
	msgs, omitted, err := LoadChatTranscript(ctx, tx, wid, tid, visitorName, emails.MaxTranscriptMessages)
	if err != nil || len(msgs) == 0 {
		return err
	}
	mail := emails.WidgetForward(emails.SiteFrom(cfg), emails.WidgetForwardData{
		WorkspaceID:   wid,
		TicketID:      tid,
		TicketNumber:  number,
		TicketSubject: subject,
		Brand:         brand,
		VisitorName:   visitorName,
		VisitorEmail:  visitorEmail,
		PageURL:       pageURL,
		HandedOff:     handedOff,
		Messages:      msgs,
		Omitted:       omitted,
		Location:      (Settings{Timezone: timezone}).Location(),
	})
	_, err = jc.InsertTx(ctx, tx, jobs.SystemEmailArgs{
		To:      recipient,
		Subject: mail.Subject,
		HTML:    mail.HTML,
		Text:    mail.Text,
		Headers: mail.Headers,
	}, &river.InsertOpts{Queue: jobs.QueueEmail, MaxAttempts: 8})
	return err
}
