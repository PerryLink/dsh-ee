package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hikariming/dsh-ee/server/internal/runtime"
	"github.com/hikariming/dsh-ee/server/internal/secret"
	"github.com/hikariming/dsh-ee/server/internal/store"
)

// runtimeUploadClient 以某位员工的身份用 multipart 上传一个文件。
func runtimeUploadClient(t *testing.T, s *Server, id int64) func(path, name string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	token := secret.Token()
	if err := s.store.CreateSession(context.Background(), secret.Hash(token), id, time.Hour); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	return func(path, name string, data []byte) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, err := mw.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		fw.Write(data)
		mw.Close()
		r := httptest.NewRequest("POST", path, &body)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
		r.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
}

func TestRuntimeChatUploadsReachSandbox(t *testing.T) {
	c, employee, admin := newRuntimeChatTest(t)
	ws := &workspaceRuntime{writes: map[string]string{}}
	c.s.opts.Runtime.Provider = ws
	ownerID, owner := employee("upload-owner")
	otherID, other := employee("upload-other")
	upload := runtimeUploadClient(t, c.s, ownerID)
	otherUpload := runtimeUploadClient(t, c.s, otherID)
	on := true
	const chat = "/api/runtime/chat"
	bot := decodeRuntimeChat[store.RuntimeBot](t, "create bot", admin("POST", runtimeBotsTestPath, runtimeChatBotBody(t, ownerID, "Reader", false, &on)), http.StatusOK)
	thread := decodeRuntimeChat[store.RuntimeChatConversation](t, "open thread", owner("POST", chat+"/conversations", fmt.Sprintf(`{"bot_id":%d}`, bot.ID)), http.StatusOK)
	threadPath := chat + "/conversations/" + strconv.FormatInt(thread.ID, 10)
	send := func(content, key string, uploads ...int64) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"content": content, "idempotency_key": key, "uploads": uploads})
		return owner("POST", threadPath+"/messages", string(body))
	}

	doc := "# 季度计划\n\n- 第三季度营收目标 1200 万\n"
	up := decodeRuntimeChat[store.RuntimeChatUpload](t, "upload", upload(threadPath+"/uploads", "../季度计划.md", []byte(doc)), http.StatusCreated)
	if up.Name != "季度计划.md" || up.Format != "md" || up.Size != int64(len(doc)) || up.TextBytes == 0 {
		t.Fatalf("upload metadata: %+v", up)
	}
	expectRuntimeChatCode(t, "other employee uploads into the thread", otherUpload(threadPath+"/uploads", "x.md", []byte("x")), http.StatusNotFound, codeRuntimeChatNotFound)
	expectRuntimeChatCode(t, "legacy word file", upload(threadPath+"/uploads", "旧文档.doc", []byte("binary")), http.StatusBadRequest, codeRuntimeChatUploadUnsupported)
	expectRuntimeChatCode(t, "too large", upload(threadPath+"/uploads", "big.txt", bytes.Repeat([]byte("a"), runtimeChatUploadMax+1)), http.StatusRequestEntityTooLarge, codeRuntimeChatUploadTooLarge)
	expectRuntimeChatCode(t, "too many", send("", "many", 1, 2, 3, 4, 5, 6), http.StatusBadRequest, codeRuntimeChatTooManyUploads)
	expectRuntimeChatCode(t, "empty without uploads", send("", "empty"), http.StatusBadRequest, codeRuntimeChatInvalidMessage)
	expectRuntimeChatCode(t, "other employee deletes", other("DELETE", fmt.Sprintf("%s/uploads/%d", chat, up.ID), ""), http.StatusNotFound, codeRuntimeChatUploadUnavailable)

	// 拖错的文件可以在发出前删掉，文件也一起删。
	wrong := decodeRuntimeChat[store.RuntimeChatUpload](t, "upload wrong", upload(threadPath+"/uploads", "拖错了.txt", []byte("oops")), http.StatusCreated)
	var stored store.RuntimeChatUpload
	if err := c.s.store.DB().QueryRowContext(context.Background(), `SELECT storage_key FROM runtime_chat_uploads WHERE id=?`, wrong.ID).Scan(&stored.StorageKey); err != nil {
		t.Fatal(err)
	}
	if rec := owner("DELETE", fmt.Sprintf("%s/uploads/%d", chat, wrong.ID), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete upload: HTTP %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(c.s.runtimeChatUploadPath(stored.StorageKey)); !os.IsNotExist(err) {
		t.Fatalf("deleted upload left its file behind: %v", err)
	}
	expectRuntimeChatCode(t, "send a deleted upload", send("看看", "deleted", wrong.ID), http.StatusConflict, codeRuntimeChatUploadUnavailable)

	// 只发附件不写字：这一轮带着附件，执行时原件和正文写进工作目录，提示词告诉机器人在哪。
	turn := decodeRuntimeChat[store.RuntimeChatTurn](t, "send attachment", send("", "doc", up.ID), http.StatusAccepted)
	if turn.Content != "" || len(turn.Attachments) != 1 || turn.Attachments[0].ID != up.ID {
		t.Fatalf("turn attachments: %+v", turn)
	}
	c.runNext()
	rel := fmt.Sprintf(".uploads/%d/季度计划.md", turn.ID)
	dir := ws.dirs[len(ws.dirs)-1]
	if ws.files[dir+"/"+rel] != doc || !strings.Contains(ws.files[dir+"/"+rel+".md"], "第三季度营收目标") {
		t.Fatalf("attachment not written into the sandbox: %v", ws.files)
	}
	note := strings.Index(ws.prompt, rel)
	current := strings.LastIndex(ws.prompt, runtimeChatEmployeeHeader)
	if note < 0 || current < 0 || note > current || !strings.Contains(ws.prompt[current:], "without a message") {
		t.Fatalf("prompt does not point at the attachment before the current message: %q", ws.prompt)
	}
	profile := decodeRuntimeChat[store.RuntimeChatBotProfile](t, "profile", owner("GET", chat+"/bots/"+strconv.FormatInt(bot.ID, 10)+"/profile", ""), http.StatusOK)
	for _, a := range profile.Artifacts {
		if strings.Contains(a.Name, "季度计划") {
			t.Fatalf("an attachment came back as a deliverable: %+v", a)
		}
	}
	history := decodeRuntimeChat[struct {
		Messages []store.RuntimeChatTurn `json:"messages"`
	}](t, "history", owner("GET", threadPath, ""), http.StatusOK)
	if len(history.Messages) != 1 || len(history.Messages[0].Attachments) != 1 || history.Messages[0].Attachments[0].Name != "季度计划.md" {
		t.Fatalf("history attachments: %+v", history.Messages)
	}
	// 发出去的附件不能再挂到别的消息上，也不能删。
	expectRuntimeChatCode(t, "reuse a sent upload", send("再看一遍", "again", up.ID), http.StatusConflict, codeRuntimeChatUploadUnavailable)
	expectRuntimeChatCode(t, "delete a sent upload", owner("DELETE", fmt.Sprintf("%s/uploads/%d", chat, up.ID), ""), http.StatusNotFound, codeRuntimeChatUploadUnavailable)

	// budget.csv 的正文副本和原件 budget.csv.md 不能落到同一个路径上。
	csv := decodeRuntimeChat[store.RuntimeChatUpload](t, "upload csv", upload(threadPath+"/uploads", "budget.csv", []byte("item,amount\nrent,100\n")), http.StatusCreated)
	md := decodeRuntimeChat[store.RuntimeChatUpload](t, "upload csv.md", upload(threadPath+"/uploads", "budget.csv.md", []byte("# 另一份预算\n")), http.StatusCreated)
	pair := decodeRuntimeChat[store.RuntimeChatTurn](t, "send pair", send("对比一下", "pair", csv.ID, md.ID), http.StatusAccepted)
	c.runNext()
	dir = ws.dirs[len(ws.dirs)-1]
	base := fmt.Sprintf("%s/.uploads/%d/", dir, pair.ID)
	renamed := fmt.Sprintf("%s%d-budget.csv.md", base, md.ID)
	if !strings.Contains(ws.files[base+"budget.csv.md"], "rent") || ws.files[renamed] != "# 另一份预算\n" || !strings.Contains(ws.prompt, renamed[len(dir)+1:]) {
		t.Fatalf("colliding attachment names: %v", ws.files)
	}

	// 只上传不发：本人还没发出的附件合计有上限。
	if _, err := c.s.store.DB().ExecContext(context.Background(), `INSERT INTO runtime_chat_uploads (owner_id, conversation_id, task_id, name, size, format, text_bytes, storage_key, created_at)
		VALUES (?,?,NULL,'hoard.txt',?,'txt',0,'hoard',?)`, ownerID, thread.ID, runtimeChatUploadPendingMax, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	expectRuntimeChatCode(t, "pending quota", upload(threadPath+"/uploads", "one-more.txt", []byte("x")), http.StatusTooManyRequests, codeRuntimeChatUploadQuota)
	// 扔下超过一天的附件会被清掉，不再占额度。
	if _, err := c.s.store.DB().ExecContext(context.Background(), `UPDATE runtime_chat_uploads SET created_at=? WHERE storage_key='hoard'`, time.Now().UTC().Add(-runtimeChatUploadTTL-time.Hour)); err != nil {
		t.Fatal(err)
	}
	decodeRuntimeChat[store.RuntimeChatUpload](t, "upload after expiry", upload(threadPath+"/uploads", "one-more.txt", []byte("x")), http.StatusCreated)
}

func TestRuntimeChatUploadPrune(t *testing.T) {
	c, employee, admin := newRuntimeChatTest(t)
	ownerID, owner := employee("prune-owner")
	upload := runtimeUploadClient(t, c.s, ownerID)
	on := true
	bot := decodeRuntimeChat[store.RuntimeBot](t, "create bot", admin("POST", runtimeBotsTestPath, runtimeChatBotBody(t, ownerID, "Reader", false, &on)), http.StatusOK)
	thread := decodeRuntimeChat[store.RuntimeChatConversation](t, "open thread", owner("POST", "/api/runtime/chat/conversations", fmt.Sprintf(`{"bot_id":%d}`, bot.ID)), http.StatusOK)
	path := fmt.Sprintf("/api/runtime/chat/conversations/%d/uploads", thread.ID)
	old := decodeRuntimeChat[store.RuntimeChatUpload](t, "old upload", upload(path, "old.txt", []byte("old")), http.StatusCreated)
	var key string
	ctx := context.Background()
	if err := c.s.store.DB().QueryRowContext(ctx, `SELECT storage_key FROM runtime_chat_uploads WHERE id=?`, old.ID).Scan(&key); err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.store.DB().ExecContext(ctx, `UPDATE runtime_chat_uploads SET created_at=? WHERE id=?`, time.Now().UTC().Add(-2*runtimeChatUploadTTL), old.ID); err != nil {
		t.Fatal(err)
	}
	decodeRuntimeChat[store.RuntimeChatUpload](t, "new upload", upload(path, "new.txt", []byte("new")), http.StatusCreated)
	if _, err := os.Stat(c.s.runtimeChatUploadPath(key)); !os.IsNotExist(err) {
		t.Fatalf("stale upload file kept: %v", err)
	}
	var n int
	if err := c.s.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM runtime_chat_uploads WHERE id=?`, old.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("stale upload row kept: %d %v", n, err)
	}
}

func TestRuntimeChatUploadFileName(t *testing.T) {
	for in, want := range map[string]string{
		"季度计划.pdf":                       "季度计划.pdf",
		"../../etc/passwd":               "passwd",
		`C:\Users\a\报告.docx`:             "报告.docx",
		".env":                           "env",
		"a\x00b:c?.txt":                  "a_b_c_.txt",
		".pdf":                           "pdf",
		"...":                            "document",
		strings.Repeat("长", 200) + ".md": strings.Repeat("长", runtimeChatUploadName) + ".md",
	} {
		if got := runtimeChatUploadFileName(in); got != want {
			t.Errorf("runtimeChatUploadFileName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestRuntimeChatUploadPurgedAfterTask：一轮结束（成功/失败/取消）之后，后台回收只删附件的原件和正文，
// DB 行保留——历史接口仍然返回文件名、大小和格式。还没结束的轮次、还没发出的附件都不受影响。
func TestRuntimeChatUploadPurgedAfterTask(t *testing.T) {
	c, employee, admin := newRuntimeChatTest(t)
	ctx := context.Background()
	ownerID, owner := employee("gc-owner")
	upload := runtimeUploadClient(t, c.s, ownerID)
	on := true
	const chat = "/api/runtime/chat"
	bot := decodeRuntimeChat[store.RuntimeBot](t, "create bot", admin("POST", runtimeBotsTestPath, runtimeChatBotBody(t, ownerID, "Reader", false, &on)), http.StatusOK)
	thread := decodeRuntimeChat[store.RuntimeChatConversation](t, "open thread", owner("POST", chat+"/conversations", fmt.Sprintf("{\"bot_id\":%d}", bot.ID)), http.StatusOK)
	threadPath := chat + "/conversations/" + strconv.FormatInt(thread.ID, 10)
	uploadAndSend := func(name, content, key string, data []byte) (store.RuntimeChatUpload, int64) {
		t.Helper()
		up := decodeRuntimeChat[store.RuntimeChatUpload](t, "upload "+name, upload(threadPath+"/uploads", name, data), http.StatusCreated)
		body, _ := json.Marshal(map[string]any{"content": content, "idempotency_key": key, "uploads": []int64{up.ID}})
		turn := decodeRuntimeChat[store.RuntimeChatTurn](t, "send "+name, owner("POST", threadPath+"/messages", string(body)), http.StatusAccepted)
		return up, turn.ID
	}
	storageKey := func(id int64) string {
		t.Helper()
		var key string
		if err := c.s.store.DB().QueryRowContext(ctx, `SELECT storage_key FROM runtime_chat_uploads WHERE id=?`, id).Scan(&key); err != nil {
			t.Fatalf("读附件存储键失败：%v", err)
		}
		return key
	}
	// filesExist 断言附件的原件和正文两个文件在 / 不在。
	filesExist := func(what string, id int64, want bool) {
		t.Helper()
		key := storageKey(id)
		for _, p := range []string{c.s.runtimeChatUploadPath(key), c.s.runtimeChatUploadPath(key) + ".md"} {
			_, err := os.Stat(p)
			if want && err != nil {
				t.Fatalf("%s：附件文件不存在 %s: %v", what, p, err)
			}
			if !want && !os.IsNotExist(err) {
				t.Fatalf("%s：附件文件没有删掉 %s", what, p)
			}
		}
	}
	// metadata 断言 DB 行还在，历史接口仍返回同样的文件名、大小和格式。
	metadata := func(what string, up store.RuntimeChatUpload, taskID int64) {
		t.Helper()
		var rows int
		if err := c.s.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM runtime_chat_uploads WHERE id=?`, up.ID).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("%s：附件 DB 行没了（%d, %v）", what, rows, err)
		}
		history := decodeRuntimeChat[runtimeChatDetail](t, what+" history", owner("GET", threadPath, ""), http.StatusOK)
		for _, m := range history.Messages {
			if m.ID != taskID {
				continue
			}
			if len(m.Attachments) != 1 || m.Attachments[0].ID != up.ID || m.Attachments[0].Name != up.Name ||
				m.Attachments[0].Size != up.Size || m.Attachments[0].Format != up.Format {
				t.Fatalf("%s：历史里的附件元数据不对：%+v，want %+v", what, m.Attachments, up)
			}
			return
		}
		t.Fatalf("%s：历史里找不到第 %d 轮", what, taskID)
	}

	// 成功的一轮：排队时不删；刚结束还在 grace 里不删；grace 到期删文件、留元数据。
	const doc = "# 季度计划\n\n- 第三季度营收目标 1200 万\n"
	okUp, okTask := uploadAndSend("成功.md", "", "gc-ok", []byte(doc))
	filesExist("排队中的轮次", okUp.ID, true)
	if n := c.s.purgeRuntimeChatUploads(ctx, 0); n != 0 {
		t.Fatalf("还没结束的轮次被回收了 %d 个文件", n)
	}
	filesExist("排队中的轮次", okUp.ID, true)
	c.runNext()
	if n := c.s.purgeRuntimeChatUploads(ctx, runtimeChatUploadPurgeGrace); n != 0 {
		t.Fatalf("刚结束、还在 grace 里的附件被回收了 %d 个文件", n)
	}
	filesExist("grace 内", okUp.ID, true)
	if n := c.s.purgeRuntimeChatUploads(ctx, 0); n != 2 {
		t.Fatalf("回收成功的轮次应该删掉原件和正文两个文件，实际 %d", n)
	}
	filesExist("成功之后", okUp.ID, false)
	metadata("成功之后", okUp, okTask)
	// DB 行不删，所以下一轮还会选中它；再跑一次是幂等的，不报错也不重复计数。
	if n := c.s.purgeRuntimeChatUploads(ctx, 0); n != 0 {
		t.Fatalf("重复回收又删了 %d 个文件", n)
	}

	// 失败的一轮：第一次失败会重新排队，第二次才到 failed 终态。
	failUp, failTask := uploadAndSend("失败.md", "算一下", "gc-fail", []byte("# 算一下\n"))
	run := c.m.run
	c.m.run = func(runtime.Command) error { return errors.New("boom") }
	c.runNext()
	c.runNext()
	c.m.run = run
	var status string
	if err := c.s.store.DB().QueryRowContext(ctx, `SELECT status FROM runtime_tasks WHERE id=?`, failTask).Scan(&status); err != nil || status != store.RuntimeFailed {
		t.Fatalf("没造出失败的一轮：%q %v", status, err)
	}
	if n := c.s.purgeRuntimeChatUploads(ctx, 0); n != 2 {
		t.Fatalf("回收失败的轮次应该删掉两个文件，实际 %d", n)
	}
	filesExist("失败之后", failUp.ID, false)
	metadata("失败之后", failUp, failTask)

	// 取消的一轮。
	cancelUp, cancelTask := uploadAndSend("取消.md", "取消吧", "gc-cancel", []byte("# 取消\n"))
	if rec := owner("POST", "/api/runtime/tasks/"+strconv.FormatInt(cancelTask, 10)+"/cancel", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("取消排队中的轮次：HTTP %d %s", rec.Code, rec.Body.String())
	}
	if n := c.s.purgeRuntimeChatUploads(ctx, 0); n != 2 {
		t.Fatalf("回收取消的轮次应该删掉两个文件，实际 %d", n)
	}
	filesExist("取消之后", cancelUp.ID, false)
	metadata("取消之后", cancelUp, cancelTask)

	// 还没发出去的附件不归回收任务管（另有 24h 过期清理）。
	pending := decodeRuntimeChat[store.RuntimeChatUpload](t, "pending upload", upload(threadPath+"/uploads", "待发.md", []byte("# 待发\n")), http.StatusCreated)
	if n := c.s.purgeRuntimeChatUploads(ctx, 0); n != 0 {
		t.Fatalf("待发附件被回收了 %d 个文件", n)
	}
	filesExist("待发附件", pending.ID, true)
}

// 预检只看原件大小（转换后的正文要到转换完才知道），真正的配额检查在写库事务里原子完成：
// 已有待发附件占到「上限 - 1 字节」时，传 1 字节的文件预检正好放行，转换出的正文让原子检查超限。
// 这时仍返回前端认识的 runtime_chat.upload_quota，而且已经写下的原件和 .md 副本都要删掉。
func TestRuntimeChatUploadQuotaCheckedAtomically(t *testing.T) {
	c, employee, admin := newRuntimeChatTest(t)
	ownerID, owner := employee("quota-owner")
	on := true
	const chat = "/api/runtime/chat"
	bot := decodeRuntimeChat[store.RuntimeBot](t, "create bot", admin("POST", runtimeBotsTestPath, runtimeChatBotBody(t, ownerID, "Reader", false, &on)), http.StatusOK)
	thread := decodeRuntimeChat[store.RuntimeChatConversation](t, "open thread", owner("POST", chat+"/conversations", fmt.Sprintf(`{"bot_id":%d}`, bot.ID)), http.StatusOK)
	path := fmt.Sprintf("%s/conversations/%d/uploads", chat, thread.ID)
	ctx := context.Background()
	// 预检口径是「已有待发合计 + 原件大小」：让它正好等于上限，预检放行；正文的 1 字节才让写库时超限。
	if _, err := c.s.store.DB().ExecContext(ctx, `INSERT INTO runtime_chat_uploads (owner_id, conversation_id, task_id, name, size, format, text_bytes, storage_key, created_at)
		VALUES (?,?,NULL,'hoard.txt',?,'txt',0,'hoard',?)`, ownerID, thread.ID, runtimeChatUploadPendingMax-1, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	upload := runtimeUploadClient(t, c.s, ownerID)
	expectRuntimeChatCode(t, "quota checked after convert", upload(path, "one-byte.txt", []byte("x")), http.StatusTooManyRequests, codeRuntimeChatUploadQuota)
	// 库里没有多出记录
	var n int
	if err := c.s.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM runtime_chat_uploads WHERE owner_id=?`, ownerID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("被配额拒绝的上传不应写库：count=%d err=%v", n, err)
	}
	// 盘上也没有孤儿文件（原件和 .md 副本都删掉了）
	entries, err := os.ReadDir(filepath.Join(c.s.opts.DataDir, runtimeChatUploadsDir))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("被配额拒绝的上传留下了文件：%v", entries)
	}
}

// 附件名二次撞名：两份 x.md 后一份会加 "<id>-" 前缀，而更早的附件正好也叫 "<id>-x.md"。
// 去重后的名字必须继续查重：三个附件各自的原件和正文副本都要保留，不能互相覆盖。
func TestRuntimeChatUploadNameCollisionKeepsBoth(t *testing.T) {
	c, employee, admin := newRuntimeChatTest(t)
	ws := &workspaceRuntime{writes: map[string]string{}}
	c.s.opts.Runtime.Provider = ws
	ownerID, owner := employee("collision-owner")
	upload := runtimeUploadClient(t, c.s, ownerID)
	on := true
	const chat = "/api/runtime/chat"
	bot := decodeRuntimeChat[store.RuntimeBot](t, "create bot", admin("POST", runtimeBotsTestPath, runtimeChatBotBody(t, ownerID, "Reader", false, &on)), http.StatusOK)
	thread := decodeRuntimeChat[store.RuntimeChatConversation](t, "open thread", owner("POST", chat+"/conversations", fmt.Sprintf(`{"bot_id":%d}`, bot.ID)), http.StatusOK)
	threadPath := chat + "/conversations/" + strconv.FormatInt(thread.ID, 10)
	uploadOne := func(what, name string, data []byte) store.RuntimeChatUpload {
		t.Helper()
		return decodeRuntimeChat[store.RuntimeChatUpload](t, what, upload(threadPath+"/uploads", name, data), http.StatusCreated)
	}

	// 上传顺序（按附件 ID）：x.md、<id>-x.md、x.md。第三份原名被占后加成 "<最后一份的 id>-x.md"，
	// 也就是第二份的名字：只加一次前缀不查重就会把第二份覆盖掉。
	middle := uploadOne("upload middle", "x.md", []byte("中间那份"))
	clash := fmt.Sprintf("%d-x.md", middle.ID+2)
	earlier := uploadOne("upload earlier", clash, []byte("更早那份"))
	last := uploadOne("upload last", "x.md", []byte("最后那份"))
	if earlier.ID != middle.ID+1 || last.ID != earlier.ID+1 {
		t.Fatalf("unexpected upload ids: %d %d %d", middle.ID, earlier.ID, last.ID)
	}
	body, _ := json.Marshal(map[string]any{"content": "对比一下", "idempotency_key": "collision", "uploads": []int64{middle.ID, earlier.ID, last.ID}})
	turn := decodeRuntimeChat[store.RuntimeChatTurn](t, "send", owner("POST", threadPath+"/messages", string(body)), http.StatusAccepted)
	c.runNext()
	dir := ws.dirs[len(ws.dirs)-1]
	base := fmt.Sprintf("%s/.uploads/%d/", dir, turn.ID)
	renamed := "2-" + clash
	for name, want := range map[string]string{
		base + "x.md":          "中间那份",
		base + "x.md.md":       "中间那份\n",
		base + clash:           "更早那份",
		base + clash + ".md":   "更早那份\n",
		base + renamed:         "最后那份",
		base + renamed + ".md": "最后那份\n",
	} {
		if ws.files[name] != want {
			t.Fatalf("colliding attachment names: %q = %q, want %q (files: %v)", name, ws.files[name], want, ws.files)
		}
	}
	for _, name := range []string{base + "x.md", base + clash, base + renamed} {
		if !strings.Contains(ws.prompt, name[len(dir)+1:]) {
			t.Fatalf("prompt does not mention %q: %q", name[len(dir)+1:], ws.prompt)
		}
	}
}

// 幂等重放不新建任务，这次请求带的新附件再也没机会挂上去：行和文件都要当场清掉，
// 不再占本人待发额度；第一次请求已经挂好的附件、以及另一个线程的待发附件都不受影响。
func TestRuntimeChatReplayDiscardsPendingUploads(t *testing.T) {
	c, employee, admin := newRuntimeChatTest(t)
	ws := &workspaceRuntime{writes: map[string]string{}}
	c.s.opts.Runtime.Provider = ws
	ctx := context.Background()
	ownerID, owner := employee("replay-owner")
	upload := runtimeUploadClient(t, c.s, ownerID)
	on := true
	const chat = "/api/runtime/chat"
	bot := decodeRuntimeChat[store.RuntimeBot](t, "create bot", admin("POST", runtimeBotsTestPath, runtimeChatBotBody(t, ownerID, "Reader", false, &on)), http.StatusOK)
	thread := decodeRuntimeChat[store.RuntimeChatConversation](t, "open thread", owner("POST", chat+"/conversations", fmt.Sprintf(`{"bot_id":%d}`, bot.ID)), http.StatusOK)
	threadPath := chat + "/conversations/" + strconv.FormatInt(thread.ID, 10)
	send := func(content, key string, uploads ...int64) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"content": content, "idempotency_key": key, "uploads": uploads})
		return owner("POST", threadPath+"/messages", string(body))
	}
	storageKey := func(id int64) string {
		t.Helper()
		var key string
		if err := c.s.store.DB().QueryRowContext(ctx, `SELECT storage_key FROM runtime_chat_uploads WHERE id=?`, id).Scan(&key); err != nil {
			t.Fatalf("storage key of upload %d: %v", id, err)
		}
		return key
	}

	first := decodeRuntimeChat[store.RuntimeChatUpload](t, "upload first", upload(threadPath+"/uploads", "first.md", []byte("# 第一份")), http.StatusCreated)
	firstKey := storageKey(first.ID)
	turn := decodeRuntimeChat[store.RuntimeChatTurn](t, "send", send("总结一下", "replay", first.ID), http.StatusAccepted)
	if len(turn.Attachments) != 1 || turn.Attachments[0].ID != first.ID {
		t.Fatalf("first turn attachments: %+v", turn)
	}

	// 重试时重新上传的附件：重放同一个幂等键不会把它挂到任何一轮上。
	second := decodeRuntimeChat[store.RuntimeChatUpload](t, "upload second", upload(threadPath+"/uploads", "second.md", []byte("# 第二份")), http.StatusCreated)
	secondKey := storageKey(second.ID)
	replay := decodeRuntimeChat[store.RuntimeChatTurn](t, "replay with a new upload", send("总结一下", "replay", second.ID), http.StatusAccepted)
	if replay.ID != turn.ID || replay.Content != turn.Content || replay.Status != turn.Status || !replay.CreatedAt.Equal(turn.CreatedAt) {
		t.Fatalf("replay changed the first turn: %+v, want %+v", replay, turn)
	}
	if len(replay.Attachments) != 1 || replay.Attachments[0].ID != first.ID {
		t.Fatalf("replay attachments changed: %+v", replay.Attachments)
	}
	var n int
	if err := c.s.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM runtime_chat_uploads WHERE id=?`, second.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("upload from the replayed request kept its row: %d %v", n, err)
	}
	if pending, err := c.s.store.RuntimeChatPendingUploadBytes(ctx, ownerID); err != nil || pending != 0 {
		t.Fatalf("replayed request left pending bytes: %d %v", pending, err)
	}
	for _, p := range []string{secondKey, secondKey + ".md"} {
		if _, err := os.Stat(c.s.runtimeChatUploadPath(p)); !os.IsNotExist(err) {
			t.Fatalf("upload from the replayed request kept %s: %v", p, err)
		}
	}
	// 第一次请求挂上去的附件原样保留。
	if _, err := os.Stat(c.s.runtimeChatUploadPath(firstKey)); err != nil {
		t.Fatalf("first request's attachment file: %v", err)
	}
	if err := c.s.store.DB().QueryRowContext(ctx, `SELECT COALESCE(task_id,0) FROM runtime_chat_uploads WHERE id=?`, first.ID).Scan(&n); err != nil || int64(n) != turn.ID {
		t.Fatalf("first request's attachment lost its turn: %d %v", n, err)
	}

	// 引用第一次就挂好的附件原样重放：仍然是幂等成功，附件不动。
	again := decodeRuntimeChat[store.RuntimeChatTurn](t, "replay the same attachments", send("总结一下", "replay", first.ID), http.StatusAccepted)
	if again.ID != turn.ID || len(again.Attachments) != 1 || again.Attachments[0].ID != first.ID {
		t.Fatalf("replaying the attached upload changed the turn: %+v", again)
	}
	if pending, err := c.s.store.RuntimeChatPendingUploadBytes(ctx, ownerID); err != nil || pending != 0 {
		t.Fatalf("pending bytes after the plain replay: %d %v", pending, err)
	}

	// 另一个线程里还没发出的附件不归这次重放管，别顺手删掉。
	otherBot := decodeRuntimeChat[store.RuntimeBot](t, "create other bot", admin("POST", runtimeBotsTestPath, runtimeChatBotBody(t, ownerID, "Writer", false, &on)), http.StatusOK)
	otherThread := decodeRuntimeChat[store.RuntimeChatConversation](t, "open other thread", owner("POST", chat+"/conversations", fmt.Sprintf(`{"bot_id":%d}`, otherBot.ID)), http.StatusOK)
	otherPath := chat + "/conversations/" + strconv.FormatInt(otherThread.ID, 10)
	otherUpload := decodeRuntimeChat[store.RuntimeChatUpload](t, "upload in another thread", upload(otherPath+"/uploads", "elsewhere.md", []byte("# 别的线程")), http.StatusCreated)
	decodeRuntimeChat[store.RuntimeChatTurn](t, "replay with another thread's upload", send("总结一下", "replay", otherUpload.ID), http.StatusAccepted)
	if pending, err := c.s.store.RuntimeChatPendingUploadBytes(ctx, ownerID); err != nil || pending != otherUpload.Size+otherUpload.TextBytes {
		t.Fatalf("another thread's pending upload: %d %v", pending, err)
	}

	// 执行这一轮：工作目录里只有第一次那份附件，提示词不提重试上传的文件。
	c.runNext()
	dir := ws.dirs[len(ws.dirs)-1]
	base := fmt.Sprintf("%s/.uploads/%d/", dir, turn.ID)
	if got := ws.files[base+"first.md"]; got != "# 第一份" {
		t.Fatalf("attachment missing from the sandbox: %v", ws.files)
	}
	attached := 0
	for name := range ws.files {
		if strings.HasPrefix(name, base) {
			attached++
		}
	}
	if attached != 2 || strings.Contains(ws.prompt, "second.md") {
		t.Fatalf("sandbox picked up a discarded upload: %v %q", ws.files, ws.prompt)
	}
	history := decodeRuntimeChat[runtimeChatDetail](t, "history", owner("GET", threadPath, ""), http.StatusOK)
	if len(history.Messages) != 1 || len(history.Messages[0].Attachments) != 1 || history.Messages[0].Attachments[0].ID != first.ID {
		t.Fatalf("history after the replay: %+v", history.Messages)
	}
}

// countReadBody 记录 handler 从请求体里实际读了多少字节。
type countReadBody struct {
	r io.Reader
	n int64
}

func (b *countReadBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n += int64(n)
	return n, err
}

func (b *countReadBody) Close() error { return nil }

// 转换名额满了要立刻 429，不能先把请求体（最大 50 MB）解析进内存再拒绝：几十个并发上传
// 同时读 body 就能把内存打爆，转换闸门等于没设。修前这里 body 会被整份读完（读字节数 > 0），
// 修后必须在读 body 之前就挡住，且任何提前返回都不能把名额漏掉。
func TestRuntimeChatUploadChecksBusyBeforeReadingBody(t *testing.T) {
	c, employee, admin := newRuntimeChatTest(t)
	ownerID, owner := employee("upload-gate-owner")
	on := true
	bot := decodeRuntimeChat[store.RuntimeBot](t, "create bot", admin("POST", runtimeBotsTestPath, runtimeChatBotBody(t, ownerID, "Reader", false, &on)), http.StatusOK)
	thread := decodeRuntimeChat[store.RuntimeChatConversation](t, "open thread", owner("POST", "/api/runtime/chat/conversations", fmt.Sprintf(`{"bot_id":%d}`, bot.ID)), http.StatusOK)
	path := fmt.Sprintf("/api/runtime/chat/conversations/%d/uploads", thread.ID)
	// 上传接口的 multipart 请求要自己造（测试客户端只会发 JSON）。
	token := secret.Token()
	if err := c.s.store.CreateSession(context.Background(), secret.Hash(token), ownerID, time.Hour); err != nil {
		t.Fatal(err)
	}
	h := c.s.Handler()
	upload := func(data []byte) *http.Request {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, err := mw.CreateFormFile("file", "big.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", path, &body)
		r.Header.Set("Content-Type", mw.FormDataContentType())
		return r
	}
	withSession := func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	}

	// 先手动塞满转换名额，模拟另外两个大文件正在转换。
	var held []func()
	t.Cleanup(func() {
		for _, release := range held {
			release()
		}
	})
	for i := 0; i < maxConcurrentKBConverts; i++ {
		release, ok := beginKBConvert()
		if !ok {
			t.Fatalf("第 %d 个转换名额应该能占到（上限 %d）", i+1, maxConcurrentKBConverts)
		}
		held = append(held, release)
	}

	// 请求体用计数 Reader：名额已满时 handler 一个字节都不该读。
	seed := bytes.Repeat([]byte("a"), 4<<20)
	probe := upload(seed)
	counting := &countReadBody{r: probe.Body}
	probe.Body = counting
	withSession(probe)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, probe)
	expectRuntimeChatCode(t, "gate full before body read", rec, http.StatusTooManyRequests, codeRuntimeChatUploadBusy)
	if counting.n != 0 {
		t.Fatalf("转换名额已满时不应该读请求体，实际读了 %d 字节", counting.n)
	}

	// 名额还回去之后闸门必须干净：正常上传成功，转换结束名额全部释放。
	for _, release := range held {
		release()
	}
	held = nil
	ok := upload([]byte("hi"))
	withSession(ok)
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, ok)
	decodeRuntimeChat[store.RuntimeChatUpload](t, "upload after release", okRec, http.StatusCreated)
	if got := len(kbConvertSlots); got != 0 {
		t.Fatalf("上传结束后转换名额没有全部释放：%d/%d 还被占着", got, maxConcurrentKBConverts)
	}
}
