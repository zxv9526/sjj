package main

// 通话信令测试：创建/邀请校验、inbox、加入、信令隔离、非参与者拒绝、
// decline/leave 结束语义、过期与代理白名单。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func setupCallTest(t *testing.T) http.HandlerFunc {
	t.Helper()
	setupChatFiles2Test(t)
	callsMu.Lock()
	calls = map[string]*callSession{}
	callsMu.Unlock()
	t.Cleanup(func() {
		callsMu.Lock()
		calls = map[string]*callSession{}
		callsMu.Unlock()
	})
	mux := http.NewServeMux()
	mux.HandleFunc("/api/calls", handleCalls)
	mux.HandleFunc("/api/calls/", handleCallSub)
	return mux.ServeHTTP
}

func decodeCall(t *testing.T, body []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("bad json %s: %v", body, err)
	}
}

func createCall(t *testing.T, h http.HandlerFunc, familyToken, body string) (string, []byte) {
	t.Helper()
	w := chatReq(h, "POST", "/api/calls", body, familyToken, false)
	if w.Code != http.StatusOK {
		t.Fatalf("create call code=%d body=%s", w.Code, w.Body)
	}
	var out struct {
		ID        string   `json:"id"`
		Video     bool     `json:"video"`
		Caller    string   `json:"caller"`
		Invitees  []string `json:"invitees"`
		CreatedAt string   `json:"created_at"`
	}
	decodeCall(t, w.Body.Bytes(), &out)
	if out.ID == "" || out.CreatedAt == "" {
		t.Fatalf("create call missing id/created_at: %s", w.Body)
	}
	if _, err := time.Parse(time.RFC3339, out.CreatedAt); err != nil {
		t.Fatalf("created_at not RFC3339: %q", out.CreatedAt)
	}
	return out.ID, w.Body.Bytes()
}

func inboxIDs(t *testing.T, h http.HandlerFunc, familyToken string) []string {
	t.Helper()
	w := chatReq(h, "GET", "/api/calls/inbox", "", familyToken, false)
	if w.Code != http.StatusOK {
		t.Fatalf("inbox code=%d body=%s", w.Code, w.Body)
	}
	var out struct {
		Calls []struct {
			ID string `json:"id"`
		} `json:"calls"`
	}
	decodeCall(t, w.Body.Bytes(), &out)
	ids := []string{}
	for _, c := range out.Calls {
		ids = append(ids, c.ID)
	}
	return ids
}

// 创建→inbox→join→双向信令，且信令只给收件人、since 分页有效。
func TestCallCreateInboxJoinSignal(t *testing.T) {
	h := setupCallTest(t)
	mom := joinMember(t, "妈妈")
	dad := joinMember(t, "爸爸")
	kid := joinMember(t, "孩子")

	// invitees 去重保序；成员令牌自报名被忽略，caller 以绑定名为准。
	id, body := createCall(t, h, mom, `{"video":true,"invitees":["爸爸","孩子","爸爸"],"name":"爸爸"}`)
	var created struct {
		Video    bool     `json:"video"`
		Caller   string   `json:"caller"`
		Invitees []string `json:"invitees"`
	}
	decodeCall(t, body, &created)
	if !created.Video || created.Caller != "妈妈" ||
		len(created.Invitees) != 2 || created.Invitees[0] != "爸爸" || created.Invitees[1] != "孩子" {
		t.Fatalf("created=%s", body)
	}

	if got := inboxIDs(t, h, dad); len(got) != 1 || got[0] != id {
		t.Fatalf("dad inbox=%v want [%s]", got, id)
	}
	if got := inboxIDs(t, h, kid); len(got) != 1 || got[0] != id {
		t.Fatalf("kid inbox=%v want [%s]", got, id)
	}
	if got := inboxIDs(t, h, mom); len(got) != 0 {
		t.Fatalf("caller inbox=%v want empty", got)
	}

	// 爸爸加入；创建者已自动 join，participants 含两人。重复 join 幂等。
	for i := 0; i < 2; i++ {
		w := chatReq(h, "POST", "/api/calls/"+id+"/join", `{}`, dad, false)
		if w.Code != http.StatusOK {
			t.Fatalf("join code=%d body=%s", w.Code, w.Body)
		}
		var st struct {
			Participants []string `json:"participants"`
			Invitees     []string `json:"invitees"`
		}
		decodeCall(t, w.Body.Bytes(), &st)
		if len(st.Participants) != 2 || st.Participants[0] != "妈妈" || st.Participants[1] != "爸爸" {
			t.Fatalf("participants=%v", st.Participants)
		}
	}
	// join 后 inbox 不再出现。
	if got := inboxIDs(t, h, dad); len(got) != 0 {
		t.Fatalf("dad inbox after join=%v want empty", got)
	}

	// 妈妈发 offer 给爸爸；爸爸能拉到，孩子（未 join 的 invitee）拉不到。
	w := chatReq(h, "POST", "/api/calls/"+id+"/signal",
		`{"to":"爸爸","type":"offer","data":"sdp-offer"}`, mom, false)
	if w.Code != http.StatusOK {
		t.Fatalf("signal code=%d body=%s", w.Code, w.Body)
	}
	var sigOut struct {
		ID int64 `json:"id"`
	}
	decodeCall(t, w.Body.Bytes(), &sigOut)
	if sigOut.ID != 1 {
		t.Fatalf("first signal id=%d want 1", sigOut.ID)
	}

	getSignals := func(familyToken, since string) (int, []callSignal, []string, bool) {
		w := chatReq(h, "GET", "/api/calls/"+id+"/signals?since="+since, "", familyToken, false)
		var out struct {
			Signals      []callSignal `json:"signals"`
			Participants []string     `json:"participants"`
			Ended        bool         `json:"ended"`
		}
		if w.Code == http.StatusOK {
			decodeCall(t, w.Body.Bytes(), &out)
		}
		return w.Code, out.Signals, out.Participants, out.Ended
	}
	code, sigs, parts, ended := getSignals(dad, "0")
	if code != http.StatusOK || len(sigs) != 1 || sigs[0].From != "妈妈" ||
		sigs[0].Type != "offer" || sigs[0].Data != "sdp-offer" || ended || len(parts) != 2 {
		t.Fatalf("dad signals code=%d sigs=%+v parts=%v ended=%v", code, sigs, parts, ended)
	}
	if _, sigs, _, _ := getSignals(dad, "1"); len(sigs) != 0 {
		t.Fatalf("dad signals since=1 %v want empty", sigs)
	}
	if _, sigs, _, _ := getSignals(kid, "0"); len(sigs) != 0 {
		t.Fatalf("kid must not see dad's signal: %v", sigs)
	}
	if _, sigs, _, _ := getSignals(mom, "0"); len(sigs) != 0 {
		t.Fatalf("sender must not see own signal: %v", sigs)
	}

	// 爸爸回 answer，妈妈拉到且序号递增。
	w = chatReq(h, "POST", "/api/calls/"+id+"/signal",
		`{"to":"妈妈","type":"answer","data":"sdp-answer"}`, dad, false)
	decodeCall(t, w.Body.Bytes(), &sigOut)
	if w.Code != http.StatusOK || sigOut.ID != 2 {
		t.Fatalf("answer code=%d id=%d body=%s", w.Code, sigOut.ID, w.Body)
	}
	if _, sigs, _, _ := getSignals(mom, "0"); len(sigs) != 1 || sigs[0].ID != 2 || sigs[0].From != "爸爸" {
		t.Fatalf("mom signals=%+v", sigs)
	}

	// 未 join 的 invitee 不能发信令；给未 join 者发信令 400；类型白名单；data 限长。
	if w := chatReq(h, "POST", "/api/calls/"+id+"/signal",
		`{"to":"妈妈","type":"ice","data":"x"}`, kid, false); w.Code != http.StatusForbidden {
		t.Fatalf("unjoined signal code=%d want 403", w.Code)
	}
	if w := chatReq(h, "POST", "/api/calls/"+id+"/signal",
		`{"to":"孩子","type":"ice","data":"x"}`, mom, false); w.Code != http.StatusBadRequest {
		t.Fatalf("signal to unjoined code=%d want 400", w.Code)
	}
	if w := chatReq(h, "POST", "/api/calls/"+id+"/signal",
		`{"to":"妈妈","type":"chat","data":"x"}`, mom, false); w.Code != http.StatusBadRequest {
		t.Fatalf("signal to self/bad type code=%d want 400", w.Code)
	}
	big := `{"to":"爸爸","type":"ice","data":"` + strings.Repeat("a", maxCallSignalData+1) + `"}`
	if w := chatReq(h, "POST", "/api/calls/"+id+"/signal", big, mom, false); w.Code != http.StatusBadRequest {
		t.Fatalf("oversize signal code=%d want 400", w.Code)
	}
}

// 创建校验：自己/非成员/人数/无鉴权；配对令牌自报名。
func TestCallCreateValidation(t *testing.T) {
	h := setupCallTest(t)
	mom := joinMember(t, "妈妈")
	joinMember(t, "爸爸")

	bad := []string{
		`{"video":false,"invitees":[]}`,
		`{"video":false,"invitees":["妈妈"]}`,    // 含自己
		`{"video":false,"invitees":["不存在的人"]}`, // 非成员
		`{"video":false,"invitees":["爸爸","不存在的人"]}`,
		`not-json`,
	}
	for _, body := range bad {
		if w := chatReq(h, "POST", "/api/calls", body, mom, false); w.Code != http.StatusBadRequest {
			t.Fatalf("create %s code=%d want 400 body=%s", body, w.Code, w.Body)
		}
	}
	// 超过 8 人（去重后）。
	names := []string{}
	for i := 0; i < 9; i++ {
		name := fmt.Sprintf("成员%d", i)
		joinMember(t, name)
		names = append(names, `"`+name+`"`)
	}
	body := `{"invitees":[` + strings.Join(names, ",") + `]}`
	if w := chatReq(h, "POST", "/api/calls", body, mom, false); w.Code != http.StatusBadRequest {
		t.Fatalf("9 invitees code=%d want 400", w.Code)
	}
	// 无令牌 401。
	if w := chatReq(h, "POST", "/api/calls", `{"invitees":["爸爸"]}`, "", false); w.Code != http.StatusUnauthorized {
		t.Fatalf("no token code=%d want 401", w.Code)
	}
	// 配对令牌：必须自报名且过 validChatName；自报名可作 caller 邀请成员。
	if w := chatReq(h, "POST", "/api/calls", `{"invitees":["爸爸"]}`, "", true); w.Code != http.StatusBadRequest {
		t.Fatalf("pairing without name code=%d want 400", w.Code)
	}
	w := chatReq(h, "POST", "/api/calls", `{"invitees":["爸爸"],"name":"机主"}`, "", true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"caller":"机主"`) {
		t.Fatalf("pairing create code=%d body=%s", w.Code, w.Body)
	}
	// 配对令牌以 invitee 名查 inbox（GET 用 query name）。
	id, _ := createCall(t, h, mom, `{"invitees":["爸爸"]}`)
	w = chatReq(h, "GET", "/api/calls/inbox?name=爸爸", "", "", true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), id) {
		t.Fatalf("pairing inbox code=%d body=%s", w.Code, w.Body)
	}
	if w := chatReq(h, "GET", "/api/calls/inbox", "", "", true); w.Code != http.StatusBadRequest {
		t.Fatalf("pairing inbox without name code=%d want 400", w.Code)
	}
}

// 非参与者（已加入家庭但不在通话里）一律 403；不存在的通话 404。
func TestCallNonParticipantRejected(t *testing.T) {
	h := setupCallTest(t)
	mom := joinMember(t, "妈妈")
	joinMember(t, "爸爸")
	grandma := joinMember(t, "奶奶")
	id, _ := createCall(t, h, mom, `{"invitees":["爸爸"]}`)

	for _, action := range []string{"join", "decline", "leave"} {
		if w := chatReq(h, "POST", "/api/calls/"+id+"/"+action, `{}`, grandma, false); w.Code != http.StatusForbidden {
			t.Fatalf("non-participant %s code=%d want 403", action, w.Code)
		}
	}
	if w := chatReq(h, "POST", "/api/calls/"+id+"/signal",
		`{"to":"妈妈","type":"offer","data":"x"}`, grandma, false); w.Code != http.StatusForbidden {
		t.Fatalf("non-participant signal code=%d want 403", w.Code)
	}
	if w := chatReq(h, "GET", "/api/calls/"+id+"/signals", "", grandma, false); w.Code != http.StatusForbidden {
		t.Fatalf("non-participant signals code=%d want 403", w.Code)
	}
	if got := inboxIDs(t, h, grandma); len(got) != 0 {
		t.Fatalf("non-invitee inbox=%v want empty", got)
	}
	if w := chatReq(h, "POST", "/api/calls/deadbeef/join", `{}`, mom, false); w.Code != http.StatusNotFound {
		t.Fatalf("unknown call join code=%d want 404", w.Code)
	}
}

// decline 后 inbox 消失、可改主意 join；leave 结束语义；caller decline 取消。
func TestCallDeclineAndLeave(t *testing.T) {
	h := setupCallTest(t)
	mom := joinMember(t, "妈妈")
	dad := joinMember(t, "爸爸")
	id, _ := createCall(t, h, mom, `{"invitees":["爸爸"]}`)

	if w := chatReq(h, "POST", "/api/calls/"+id+"/decline", `{}`, dad, false); w.Code != http.StatusOK {
		t.Fatalf("decline code=%d body=%s", w.Code, w.Body)
	}
	if got := inboxIDs(t, h, dad); len(got) != 0 {
		t.Fatalf("inbox after decline=%v want empty", got)
	}
	// 改主意 join 仍可。
	if w := chatReq(h, "POST", "/api/calls/"+id+"/join", `{}`, dad, false); w.Code != http.StatusOK {
		t.Fatalf("join after decline code=%d body=%s", w.Code, w.Body)
	}
	// caller 先离开、爸爸还在：未结束；爸爸再离开：无人且 caller 已离开→结束。
	w := chatReq(h, "POST", "/api/calls/"+id+"/leave", `{}`, mom, false)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"ended":true`) {
		t.Fatalf("caller leave code=%d body=%s", w.Code, w.Body)
	}
	w = chatReq(h, "POST", "/api/calls/"+id+"/leave", `{}`, dad, false)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ended":true`) {
		t.Fatalf("last leave code=%d body=%s", w.Code, w.Body)
	}
	// ended 后 join/signal 410，signals 仍可拉且 ended:true，leave 幂等 200。
	if w := chatReq(h, "POST", "/api/calls/"+id+"/join", `{}`, dad, false); w.Code != http.StatusGone {
		t.Fatalf("join ended code=%d want 410", w.Code)
	}
	if w := chatReq(h, "POST", "/api/calls/"+id+"/signal",
		`{"to":"妈妈","type":"bye","data":""}`, dad, false); w.Code != http.StatusGone {
		t.Fatalf("signal ended code=%d want 410", w.Code)
	}
	w = chatReq(h, "GET", "/api/calls/"+id+"/signals", "", dad, false)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ended":true`) {
		t.Fatalf("signals ended code=%d body=%s", w.Code, w.Body)
	}
	if w := chatReq(h, "POST", "/api/calls/"+id+"/leave", `{}`, dad, false); w.Code != http.StatusOK {
		t.Fatalf("leave ended code=%d want 200", w.Code)
	}

	// caller decline = 取消：invitee inbox 消失、join 410。
	id2, _ := createCall(t, h, mom, `{"invitees":["爸爸"]}`)
	if w := chatReq(h, "POST", "/api/calls/"+id2+"/decline", `{}`, mom, false); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"ended":true`) {
		t.Fatalf("caller decline code=%d body=%s", w.Code, w.Body)
	}
	if got := inboxIDs(t, h, dad); len(got) != 0 {
		t.Fatalf("inbox after caller cancel=%v want empty", got)
	}
	if w := chatReq(h, "POST", "/api/calls/"+id2+"/join", `{}`, dad, false); w.Code != http.StatusGone {
		t.Fatalf("join cancelled code=%d want 410", w.Code)
	}
}

// inbox 90 秒窗口与 2 小时过期清理；代理白名单放行通话路径。
func TestCallInboxWindowExpiryAndProxy(t *testing.T) {
	h := setupCallTest(t)
	mom := joinMember(t, "妈妈")
	dad := joinMember(t, "爸爸")
	id, _ := createCall(t, h, mom, `{"invitees":["爸爸"]}`)

	backdate := func(d time.Duration) {
		callsMu.Lock()
		calls[id].CreatedAt = time.Now().Add(-d)
		callsMu.Unlock()
	}
	backdate(91 * time.Second)
	if got := inboxIDs(t, h, dad); len(got) != 0 {
		t.Fatalf("inbox after 91s=%v want empty", got)
	}
	// 超 inbox 窗口但未过期：仍可凭 id join。
	if w := chatReq(h, "POST", "/api/calls/"+id+"/join", `{}`, dad, false); w.Code != http.StatusOK {
		t.Fatalf("join after inbox window code=%d body=%s", w.Code, w.Body)
	}
	backdate(callTTL + time.Minute)
	if w := chatReq(h, "POST", "/api/calls/"+id+"/join", `{}`, dad, false); w.Code != http.StatusNotFound {
		t.Fatalf("join expired code=%d want 404", w.Code)
	}

	for _, p := range []string{"/api/calls", "/api/calls/inbox", "/api/calls/abc/join", "/api/calls/abc/signals"} {
		if !proxyPathAllowed(p) {
			t.Fatalf("proxyPathAllowed(%q)=false want true", p)
		}
	}
	if proxyPathAllowed("/api/callsx") {
		t.Fatalf("proxyPathAllowed(/api/callsx)=true want false")
	}
}
