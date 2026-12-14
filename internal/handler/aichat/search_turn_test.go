package aichat

// 本文件测试搜索草稿流程的完结方式判定：模型通过输出里的 needUserConfirm
// 标记表态本轮是「可执行草稿」还是「需要用户确认」。追问轮不得下发
// search_draft（前端会当可执行草稿校验并报错），而是与 normal 流一样以正文
// 完结；模型漏写标记时回炉一次，重试后仍不表态则按可执行草稿处理。

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
)

func TestClassifySearchTurn(t *testing.T) {
	const question = `"message":"请确认「共用图」对应哪个字段。"`
	cases := []struct {
		name string
		json string
		want searchTurnKind
	}{
		{"标记 true 即便带了条件也按需确认", `{"message":"两条已可生成，但共用图请确认","needUserConfirm":true,` +
			`"conditions":[{"field":"state"}],"searchBody":{"filters":[{"property":"state"}]}}`, searchTurnNeedConfirm},
		{"标记 true 的追问", `{` + question + `,"needUserConfirm":true,"conditions":[],"searchBody":{"filters":[]}}`, searchTurnNeedConfirm},
		{"旧格式只带 error 视为需确认", `{` + question + `,"error":"noFieldMatch","conditions":[],"searchBody":{"filters":[]}}`, searchTurnNeedConfirm},
		{"标记 false 的空草稿是可执行结果", `{"message":"已刷新","needUserConfirm":false,"conditions":[],"searchBody":{"filters":[]}}`, searchTurnExecutable},
		{"未标记但有 filters", `{"message":"已整理出 1 条","conditions":[],"searchBody":{"filters":[{"property":"name"}]}}`, searchTurnExecutable},
		{"未标记但有 conditions", `{"message":"已整理出 1 条","conditions":[{"field":"name"}],"searchBody":{"filters":[]}}`, searchTurnExecutable},
		{"线上场景：未标记、conditions 缺失、filters 为空", `{"message":"共用图在当前可查询字段中找不到对应字段，请确认。",` +
			`"searchBody":{"itemTypeId":"Part","filters":[]}}`, searchTurnUndeclared},
		{"未标记且 searchBody 缺失", `{"message":"请确认"}`, searchTurnUndeclared},
		{"未标记且 searchBody 不是合法 JSON", `{"message":"请确认","searchBody":[]}`, searchTurnUndeclared},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := parseSearchResult(tc.json)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got := classifySearchTurn(result); got != tc.want {
				t.Fatalf("classifySearchTurn = %v, want %v", got, tc.want)
			}
		})
	}
	if got := classifySearchTurn(nil); got != searchTurnUndeclared {
		t.Fatalf("classifySearchTurn(nil) = %v, want undeclared", got)
	}

	// 指针语义：显式 false 与未声明必须能区分，这是回炉重试的触发依据。
	absent, _ := parseSearchResult(`{"message":"x"}`)
	explicitFalse, _ := parseSearchResult(`{"message":"x","needUserConfirm":false}`)
	if absent.NeedUserConfirm != nil {
		t.Fatalf("absent marker should decode as nil pointer, got %v", *absent.NeedUserConfirm)
	}
	if explicitFalse.NeedUserConfirm == nil || *explicitFalse.NeedUserConfirm {
		t.Fatalf("explicit false should decode as non-nil false pointer: %+v", explicitFalse.NeedUserConfirm)
	}
}

// runSearchTurn 用固定的模型最终输出走一轮搜索草稿流程。repairResponses 是
// 纠正重试时对话模型的应答（下标 0 对应第一次重试）；不传则让重试不可用
// （模型服务直接报错）。返回 SSE 事件、捕获重试调用的模型、落库记录。
func runSearchTurn(
	t *testing.T,
	rules *AIConditionRules,
	final string,
	repairResponses ...string,
) ([]AIEvent, *sequenceChatModel, *fakeApprovalMessageService) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("POST", "/ai/chat", nil)

	msgSvc := &fakeApprovalMessageService{}
	model := &sequenceChatModel{responses: repairResponses}
	h := &AIChatHandler{
		messageService:     msgSvc,
		customAgentService: &errCustomAgentService{}, // 推荐问题生成跳过
	}
	if len(repairResponses) > 0 {
		h.modelService = &fakeSuggestModelService{model: model}
	} else {
		h.modelService = &errModelService{}
	}
	deps := &searchDraftDeps{
		h:       h,
		agent:   &types.CustomAgent{Config: types.CustomAgentConfig{ModelID: "model-x"}},
		message: "有人上锁的标准件共绘图",
		searchFields: []AISearchField{
			{Name: "state", Label: "状态", Type: "text"},
		},
		rules: rules,
		lang:  "繁體中文",
	}
	req := &AIChatRequest{Version: AIProtocolVersion, ConversationID: "conv-confirm", RequestID: "req-confirm"}
	done := make(chan struct{})
	base := newAIStreamTranslator(h, c, req, &types.Message{ID: "m1", SessionID: "s1"}, 1, done)
	translator := newSearchDraftTranslator(base, deps)
	bus := event.NewEventBus()
	translator.subscribe(bus)

	if err := bus.EmitAndWait(context.Background(), event.Event{
		Type: event.EventAgentComplete,
		Data: event.AgentCompleteData{FinalAnswer: final},
	}); err != nil {
		t.Fatalf("emit complete: %v", err)
	}
	return parseSSEFrames(t, recorder.Body.String()), model, msgSvc
}

func eventTypes(frames []AIEvent) []string {
	out := make([]string, 0, len(frames))
	for _, f := range frames {
		out = append(out, f.Type)
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestSearchTurnNeedConfirmAnswersAsText 覆盖模型明确表态「需要用户确认」的
// 轮次：不下发 search_draft，追问作为正文流式给出并以 answer_done 结束；
// 助手消息落库为纯文本，不写结构化载荷。
func TestSearchTurnNeedConfirmAnswersAsText(t *testing.T) {
	const question = "「共用圖」在当前可查询字段中找不到对应字段，请确认判别依据。"
	cases := []struct {
		name string
		json string
	}{
		{"needUserConfirm 标记", `{"message":"` + question + `","needUserConfirm":true,"conditions":[],"searchBody":{"itemTypeId":"Part","filters":[]}}`},
		{"旧格式 error", `{"error":"noFieldMatch","message":"` + question + `","conditions":[],"searchBody":{"itemTypeId":"Part","filters":[]}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 重试模型可用但不应被调用：模型已经表态。
			frames, model, msgSvc := runSearchTurn(t, nil, tc.json, "should not be called")

			if want := []string{AIEventAnswerChunk, AIEventAnswerDone}; !equalStrings(eventTypes(frames), want) {
				t.Fatalf("events = %v, want %v", eventTypes(frames), want)
			}
			if frames[0].Content != question || frames[0].Done {
				t.Fatalf("answer_chunk = %q done=%v, want the follow-up question as a non-terminal chunk", frames[0].Content, frames[0].Done)
			}
			if !frames[1].Done {
				t.Fatal("answer_done must be the terminal frame")
			}
			if len(model.calls) != 0 {
				t.Fatalf("repair calls = %d, want 0", len(model.calls))
			}
			if len(msgSvc.updated) != 1 {
				t.Fatalf("assistant message updates = %d, want 1 (content only)", len(msgSvc.updated))
			}
			if got := msgSvc.updated[0].Content; got != question {
				t.Fatalf("persisted content = %q, want the follow-up question", got)
			}
			if payload := msgSvc.updated[0].AIStructuredPayload; payload != nil {
				t.Fatalf("follow-up turn must not persist a structured payload: %s", payload)
			}
		})
	}
}

// TestSearchTurnUndeclaredRetriesForMarker 覆盖线上实际问题：模型输出追问，
// 但既没有 needUserConfirm 标记也没有任何条件（空草稿）。后端应回炉一次让
// 模型表态，并按重试结果结束本轮。
func TestSearchTurnUndeclaredRetriesForMarker(t *testing.T) {
	const undeclared = `{"message":"` + "「共用圖」在当前可查询字段中找不到对应字段，请先确认。" + `",` +
		`"searchBody":{"itemTypeId":"CF205347C814DD1AF056875E0A880AC","filters":[]},"suggestions":[]}`

	t.Run("重试补上标记则正文完结", func(t *testing.T) {
		const repaired = `{"message":"请确认「共用圖」对应哪个字段。","needUserConfirm":true,"conditions":[],"searchBody":{"itemTypeId":"Part","filters":[]}}`
		frames, model, msgSvc := runSearchTurn(t, nil, undeclared, repaired)

		if want := []string{AIEventAnswerChunk, AIEventAnswerDone}; !equalStrings(eventTypes(frames), want) {
			t.Fatalf("events = %v, want %v", eventTypes(frames), want)
		}
		if frames[0].Content != "请确认「共用圖」对应哪个字段。" {
			t.Fatalf("answer_chunk = %q, want the repaired question", frames[0].Content)
		}
		if len(model.calls) != 1 {
			t.Fatalf("repair calls = %d, want 1", len(model.calls))
		}
		call := model.calls[0]
		if len(call) != 4 || call[2].Content != undeclared {
			t.Fatalf("repair messages = %d, want 4 with the offending output as the assistant turn", len(call))
		}
		if !strings.Contains(call[3].Content, "needUserConfirm") {
			t.Fatalf("repair instruction should ask for the needUserConfirm marker: %q", call[3].Content)
		}
		if got := msgSvc.updated[0].Content; got != "请确认「共用圖」对应哪个字段。" {
			t.Fatalf("persisted content = %q, want the repaired question", got)
		}
	})

	t.Run("重试明确可执行则照常下发草稿", func(t *testing.T) {
		const executable = `{"message":"已刷新，当前无搜索条件。","needUserConfirm":false,"conditions":[],"searchBody":{"itemTypeId":"Part","filters":[]}}`
		frames, model, msgSvc := runSearchTurn(t, nil, undeclared, executable)

		if want := []string{AIEventSearchDraft}; !equalStrings(eventTypes(frames), want) {
			t.Fatalf("events = %v, want %v", eventTypes(frames), want)
		}
		if frames[0].Message != "已刷新，当前无搜索条件。" {
			t.Fatalf("search_draft message = %q", frames[0].Message)
		}
		if len(model.calls) != 1 {
			t.Fatalf("repair calls = %d, want 1", len(model.calls))
		}
		// 落库的是纠正后的原文，而不是纠正前那份未表态的输出。
		if got := msgSvc.updated[0].Content; got != executable {
			t.Fatalf("persisted content = %q, want the repaired output", got)
		}
		var payload AIChatEventPayload
		if err := json.Unmarshal(msgSvc.updated[1].AIStructuredPayload, &payload); err != nil {
			t.Fatalf("decode ai chat payload: %v", err)
		}
		if payload.EventType != AIEventSearchDraft {
			t.Fatalf("payload eventType = %q", payload.EventType)
		}
	})

	t.Run("重试仍不表态则按可执行草稿处理", func(t *testing.T) {
		// 模型被问过一次仍原样输出：后端不再追问，也不解析用户原话去猜。
		frames, model, msgSvc := runSearchTurn(t, nil, undeclared, undeclared)

		if want := []string{AIEventSearchDraft}; !equalStrings(eventTypes(frames), want) {
			t.Fatalf("events = %v, want %v", eventTypes(frames), want)
		}
		if len(model.calls) != 1 {
			t.Fatalf("repair calls = %d, want exactly 1", len(model.calls))
		}
		if len(msgSvc.updated) != 2 {
			t.Fatalf("assistant message updates = %d, want content then payload", len(msgSvc.updated))
		}
	})

	t.Run("重试输出缺 message 则保留原输出", func(t *testing.T) {
		frames, _, msgSvc := runSearchTurn(t, nil, undeclared, `{"needUserConfirm":true,"conditions":[],"searchBody":{"filters":[]}}`)

		if want := []string{AIEventSearchDraft}; !equalStrings(eventTypes(frames), want) {
			t.Fatalf("events = %v, want %v (original output kept, treated as executable)", eventTypes(frames), want)
		}
		if got := msgSvc.updated[0].Content; got != undeclared {
			t.Fatalf("persisted content = %q, want the original output", got)
		}
	})

	t.Run("重试不可用则保留原输出", func(t *testing.T) {
		frames, _, msgSvc := runSearchTurn(t, nil, undeclared)

		if want := []string{AIEventSearchDraft}; !equalStrings(eventTypes(frames), want) {
			t.Fatalf("events = %v, want %v", eventTypes(frames), want)
		}
		if got := msgSvc.updated[0].Content; got != undeclared {
			t.Fatalf("persisted content = %q, want the original output", got)
		}
	})
}

// TestSearchTurnExecutableSkipsRepair 覆盖正常的可执行草稿：模型已表态或已
// 给出条件，不做纠正重试，照常硬校验后下发 search_draft。
func TestSearchTurnExecutableSkipsRepair(t *testing.T) {
	cases := []struct {
		name string
		json string
	}{
		{"带条件", `{"message":"已整理出 1 条搜索条件，请确认。","conditions":[],"searchBody":{"itemTypeId":"Part","filters":[{"property":"state","condition":"eq","value":"*編輯中*"}]}}`},
		{"显式 false 的空草稿", `{"message":"已刷新，当前无搜索条件。","needUserConfirm":false,"conditions":[],"searchBody":{"itemTypeId":"Part","filters":[]}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frames, model, _ := runSearchTurn(t, nil, tc.json, "should not be called")

			if want := []string{AIEventSearchDraft}; !equalStrings(eventTypes(frames), want) {
				t.Fatalf("events = %v, want %v", eventTypes(frames), want)
			}
			if len(model.calls) != 0 {
				t.Fatalf("repair calls = %d, want 0", len(model.calls))
			}
		})
	}
}

// TestSearchTurnHardValidationFailureStaysClarification 确认「条件不合法」仍走
// 原有的 need_clarification：那是模型给出了条件但无法安全映射，与「模型主动
// 追问」是两类问题，不并入正文完结。
func TestSearchTurnHardValidationFailureStaysClarification(t *testing.T) {
	const draft = `{"message":"已整理出 1 条搜索条件，请确认。","needUserConfirm":false,` +
		`"conditions":[{"field":"state","label":"状态","type":"text","operator":"greaterThan","value":"5"}],` +
		`"searchBody":{"itemTypeId":"Part","filters":[{"property":"state","condition":"gt","value":5}]}}`
	rules := &AIConditionRules{OperatorsByType: map[string][]string{"text": {"equals"}}}

	frames, model, msgSvc := runSearchTurn(t, rules, draft, "should not be called")

	if want := []string{AIEventNeedClarification}; !equalStrings(eventTypes(frames), want) {
		t.Fatalf("events = %v, want %v", eventTypes(frames), want)
	}
	if len(frames[0].Unmatched) != 1 || frames[0].Unmatched[0].Reason != "invalid_operator" {
		t.Fatalf("unmatched = %+v, want invalid_operator", frames[0].Unmatched)
	}
	if len(model.calls) != 0 {
		t.Fatalf("repair calls = %d, want 0", len(model.calls))
	}
	if len(msgSvc.updated) != 1 {
		t.Fatalf("assistant message updates = %d, want 1 (no payload for a rejected draft)", len(msgSvc.updated))
	}
}
