package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

func TestLarkCardsAndStableTopicReceipts(t *testing.T) {
	type call struct {
		method, path string
		body         map[string]any
	}
	requests := make(chan call, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			fmt.Fprint(w, `{"code":0,"tenant_access_token":"fixture-only","expire":7200}`)
			return
		}
		body := make(map[string]any)
		if r.Method != http.MethodGet {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		requests <- call{r.Method, r.URL.Path, body}
		switch r.URL.Path {
		case "/open-apis/im/v1/messages":
			if r.URL.Query().Get("receive_id_type") != "chat_id" {
				t.Error("create message does not target chat_id")
			}
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_root"}}`)
		case "/open-apis/im/v1/messages/om_root":
			fmt.Fprint(w, `{"code":0,"data":{"items":[{"message_id":"om_root","thread_id":"omt_role"}]}}`)
		case "/open-apis/im/v1/messages/om_root/reply":
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_card"}}`)
		case "/open-apis/im/v1/messages/om_card":
			fmt.Fprint(w, `{"code":0}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	transport := newLarkTransport("fixture_app", "fixture_secret", server.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for range 2 {
		topic, err := transport.CreateTopic(ctx, "oc_group", "role-1", "Worker")
		if err != nil || topic != (Topic{RootID: "om_root", ThreadID: "omt_role"}) {
			t.Fatalf("create topic: %+v, %v", topic, err)
		}
	}
	first, firstLookup, second, secondLookup := <-requests, <-requests, <-requests, <-requests
	for _, lookup := range []call{firstLookup, secondLookup} {
		if lookup.method != http.MethodGet || lookup.path != "/open-apis/im/v1/messages/om_root" {
			t.Fatalf("missing topic ID was not read back through the root message: %+v", lookup)
		}
	}
	if first.method != http.MethodPost || first.body["receive_id"] != "oc_group" ||
		first.body["msg_type"] != "text" || first.body["uuid"] != second.body["uuid"] || first.body["uuid"] == "" {
		t.Fatalf("unstable create requests: %+v %+v", first, second)
	}
	card := Card{Title: "确认", Markdown: "工作区状态", Controls: []Control{
		{Label: "批准", Value: map[string]any{"decision": "accept"}},
		{Label: "回复", Fields: []FormField{{QuestionID: "foo", Label: "范围"}, {QuestionID: "bar", Label: "方式"}}, Value: map[string]any{"prompt_id": "42"}},
	}}
	id, err := transport.WriteCard(ctx, Target{ChatID: "oc_group", RootID: "om_root"}, "prompt-42", card)
	if err != nil || id != "om_card" {
		t.Fatalf("reply with card: %q, %v", id, err)
	}
	reply := <-requests
	content, _ := reply.body["content"].(string)
	if reply.path != "/open-apis/im/v1/messages/om_root/reply" || reply.body["msg_type"] != "interactive" ||
		reply.body["reply_in_thread"] != true || reply.body["uuid"] == first.body["uuid"] ||
		!strings.Contains(content, `"tag":"form"`) || !strings.Contains(content, `"name":"agt_answer_1_0"`) ||
		!strings.Contains(content, `"name":"agt_answer_1_1"`) ||
		!strings.Contains(content, `"action_type":"form_submit"`) || !strings.Contains(content, `"decision":"accept"`) {
		t.Fatalf("invalid thread card: %+v", reply)
	}
	id, err = transport.WriteCard(ctx, Target{MessageID: id}, "prompt-42", Card{Title: "确认", Markdown: "已处理"})
	if err != nil || id != "om_card" {
		t.Fatalf("patch card: %q, %v", id, err)
	}
	patch := <-requests
	if patch.method != http.MethodPatch || patch.path != "/open-apis/im/v1/messages/om_card" ||
		strings.Contains(fmt.Sprint(patch.body["content"]), "button") {
		t.Fatalf("closed card retained controls or was reposted: %+v", patch)
	}
}

func TestLarkWebSocketReconnectAndDispatch(t *testing.T) {
	sockets := make(chan *websocket.Conn, 2)
	upgrader := websocket.Upgrader{}
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	mux.HandleFunc(larkws.GenEndpointUri, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(larkws.EndpointResp{Data: &larkws.Endpoint{
			Url:          "ws" + strings.TrimPrefix(server.URL, "http") + "/ws?device_id=fixture&service_id=42",
			ClientConfig: &larkws.ClientConfig{ReconnectCount: 2, PingInterval: 3600},
		}})
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		sockets <- conn
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connects := make(chan struct{}, 2)
	messages := make(chan Message, 2)
	actions := make(chan Action, 1)
	done := make(chan error, 1)
	transport := newLarkTransport("fixture_app", "fixture_secret", server.URL)
	go func() {
		done <- transport.Listen(ctx, Handlers{
			Connect: func() { connects <- struct{}{} },
			Message: func(_ context.Context, message Message) error { messages <- message; return nil },
			Action: func(_ context.Context, action Action) (string, error) {
				actions <- action
				return "答复已记录", nil
			},
		})
	}()
	receive(t, ctx, connects)
	first := receive(t, ctx, sockets)
	defer first.Close()
	sendLarkEvent(t, first, "first", receivedLarkMessage("evt_bot", "app"))
	larkAck(t, first, "first")
	sendLarkEvent(t, first, "second", receivedLarkMessage("evt_user", "user"))
	message := receive(t, ctx, messages)
	if message != (Message{EventID: "evt_user", ChatID: "oc_group", RootID: "om_root", ThreadID: "omt_role",
		MessageID: "om_msg", SenderID: "ou_user", Text: "本机任务"}) {
		t.Fatalf("message routing or bot filter: %+v", message)
	}
	larkAck(t, first, "second")
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	receive(t, ctx, connects)
	second := receive(t, ctx, sockets)
	defer second.Close()
	sendLarkEvent(t, second, "action", `{"schema":"2.0","header":{"event_id":"evt_action","event_type":"card.action.trigger"},"event":{"operator":{"open_id":"ou_user"},"context":{"open_chat_id":"oc_group","open_message_id":"om_card"},"action":{"name":"agt_submit_1","value":{"prompt_id":"42","decision":"input","question_fields":{"agt_answer_1_0":"foo","agt_answer_1_1":"bar"}},"form_value":{"agt_answer_1_0":"答复一","agt_answer_1_1":"答复二"}}}}`)
	action := receive(t, ctx, actions)
	if action.EventID != "evt_action" || action.ChatID != "oc_group" || action.MessageID != "om_card" ||
		action.SenderID != "ou_user" || action.Value["prompt_id"] != "42" {
		t.Fatalf("card callback: %+v", action)
	}
	answer, err := cardAnswer(action)
	if err != nil || string(answer) != `{"answers":{"bar":["答复二"],"foo":["答复一"]}}` {
		t.Fatalf("form answers: %s, %v", answer, err)
	}
	delete(action.Form, "agt_answer_1_0")
	if _, err := cardAnswer(action); err == nil {
		t.Fatal("incomplete form was accepted")
	}
	var reply struct {
		Toast struct {
			Content string `json:"content"`
		} `json:"toast"`
	}
	if err := json.Unmarshal(larkAck(t, second, "action"), &reply); err != nil || reply.Toast.Content != "答复已记录" {
		t.Fatalf("card toast did not reach the gateway: %+v, %v", reply, err)
	}
	cancel()
	if err := receive(t, context.Background(), done); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func receivedLarkMessage(eventID, senderType string) string {
	return fmt.Sprintf(`{"schema":"2.0","header":{"event_id":%q,"event_type":"im.message.receive_v1"},"event":{"sender":{"sender_type":%q,"sender_id":{"open_id":"ou_user"}},"message":{"message_id":"om_msg","root_id":"om_root","thread_id":"omt_role","chat_id":"oc_group","chat_type":"topic_group","message_type":"text","content":"{\"text\":\"本机任务\"}"}}}`, eventID, senderType)
}

func sendLarkEvent(t *testing.T, conn *websocket.Conn, id, payload string) {
	t.Helper()
	frame := larkws.Frame{Method: int32(larkws.FrameTypeData), Service: 42, Payload: []byte(payload)}
	headers := larkws.Headers{}
	headers.Add(larkws.HeaderType, string(larkws.MessageTypeEvent))
	headers.Add(larkws.HeaderMessageID, id)
	frame.Headers = headers
	wire, err := frame.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	if err := conn.WriteMessage(websocket.BinaryMessage, wire); err != nil {
		t.Fatal(err)
	}
}

func receive[T any](t *testing.T, ctx context.Context, values <-chan T) T {
	t.Helper()
	select {
	case value := <-values:
		return value
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SDK transport")
	}
	var zero T
	return zero
}

func larkAck(t *testing.T, conn *websocket.Conn, id string) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		var frame larkws.Frame
		if err := frame.Unmarshal(raw); err != nil {
			t.Fatal(err)
		}
		if larkws.Headers(frame.Headers).GetString(larkws.HeaderMessageID) != id {
			continue
		}
		var reply larkws.Response
		if err := json.Unmarshal(frame.Payload, &reply); err != nil || reply.StatusCode != http.StatusOK {
			t.Fatalf("ack for %s: %s, %v", id, frame.Payload, err)
		}
		return reply.Data
	}
}

func TestLarkCreatesTopicGroupWithOperators(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("failure=%t", fail), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
					fmt.Fprint(w, `{"code":0,"tenant_access_token":"fixture-group","expire":7200}`)
					return
				}
				if r.Method != "POST" || r.URL.Path != "/open-apis/im/v1/chats" || r.URL.Query().Get("user_id_type") != "open_id" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				var body struct {
					Name       string   `json:"name"`
					ChatMode   string   `json:"chat_mode"`
					UserIDList []string `json:"user_id_list"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body.Name != "AGT · room" || body.ChatMode != "topic" || len(body.UserIDList) != 1 || body.UserIDList[0] != "ou_operator" {
					t.Errorf("incorrect group request: %+v", body)
				}
				if fail {
					fmt.Fprint(w, `{"code":999,"msg":"fixture denied"}`)
				} else {
					fmt.Fprint(w, `{"code":0,"data":{"chat_id":"oc_created"}}`)
				}
			}))
			defer server.Close()
			transport := newLarkTransport("fixture_create", "fixture_secret", server.URL)
			chat, err := transport.CreateTopicGroup(context.Background(), "AGT · room", []string{"ou_operator"})
			if fail {
				if err == nil || chat != "" {
					t.Fatalf("chat=%q err=%v", chat, err)
				}
			} else if err != nil || chat != "oc_created" {
				t.Fatalf("chat=%q err=%v", chat, err)
			}
		})
	}
}
