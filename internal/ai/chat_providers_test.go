package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOpenAIChatPreservesToolCallExtraContent(t *testing.T) {
	var seenBodies []map[string]any
	turn := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		seenBodies = append(seenBodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		turn++
		if turn == 1 {
			_, _ = io.WriteString(w, "data: {\"model\":\"gemini-3.8-flash\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"extra_content\":{\"google\":{\"thought_signature\":\"sig-123\"}},\"function\":{\"name\":\"search_knowledge\",\"arguments\":\"{\\\"query\\\":\\\"netflix\\\"}\"}}]}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"model\":\"gemini-3.8-flash\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Done\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	provider := NewOpenAI(server.URL, "test-key")
	turns := []ChatTurn{{Role: "user", Text: "How do I connect Netflix?"}}
	first, err := provider.Chat(context.Background(), ChatRequest{Model: "gemini-3.8-flash", Turns: turns}, nil)
	if err != nil {
		t.Fatalf("first Chat call failed: %v", err)
	}
	if len(first.Calls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(first.Calls))
	}
	if string(first.Calls[0].ExtraContent) != `{"google":{"thought_signature":"sig-123"}}` {
		t.Fatalf("unexpected ExtraContent: %s", first.Calls[0].ExtraContent)
	}

	turns = append(turns,
		ChatTurn{Role: "assistant", Text: first.Text, Calls: first.Calls},
		ChatTurn{Role: "user", Results: []ToolResult{{CallID: first.Calls[0].ID, Content: "Use Chrome."}}},
	)
	second, err := provider.Chat(context.Background(), ChatRequest{Model: "gemini-3.8-flash", Turns: turns}, nil)
	if err != nil {
		t.Fatalf("second Chat call failed: %v", err)
	}
	if second.Text != "Done" {
		t.Fatalf("unexpected second turn text: %q", second.Text)
	}

	msgs := seenBodies[1]["messages"].([]any)
	assistantMsg := msgs[1].(map[string]any)
	toolCalls := assistantMsg["tool_calls"].([]any)
	firstTC := toolCalls[0].(map[string]any)
	extra, ok := firstTC["extra_content"].(map[string]any)
	if !ok {
		t.Fatalf("expected extra_content echoed in turn 2 payload: %#v", firstTC)
	}
	google, _ := extra["google"].(map[string]any)
	if google["thought_signature"] != "sig-123" {
		t.Fatalf("expected thought_signature preserved, got %#v", extra)
	}

	bodyNoExtra := provider.chatBody(ChatRequest{
		Model: "gpt-test",
		Turns: []ChatTurn{{
			Role:  "assistant",
			Calls: []ToolCall{{ID: "call_plain", Name: "search_knowledge", Input: json.RawMessage(`{}`)}},
		}},
	})
	plainJSON, _ := json.Marshal(bodyNoExtra)
	if json.Unmarshal(plainJSON, &map[string]any{}) != nil {
		t.Fatal("invalid json")
	}
	var parsed struct {
		Messages []struct {
			ToolCalls []map[string]any `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(plainJSON, &parsed); err != nil {
		t.Fatal(err)
	}
	if _, exists := parsed.Messages[0].ToolCalls[0]["extra_content"]; exists {
		t.Fatalf("expected extra_content omitted when empty: %s", plainJSON)
	}
}
