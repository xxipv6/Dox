package desktop

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func waitTasksDone(t *testing.T, b *DoxBridge, ids []string) []transferTaskLite {
	t.Helper()
	type taskMap map[string]transferTaskLite
	deadline := time.Now().Add(60 * time.Second)
	settled := map[string]bool{}
	var last map[string]transferTaskLite
	for time.Now().Before(deadline) {
		raw := mustCall(t, b, "listTransfers")
		var list []transferTaskLite
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			t.Fatalf("listTransfers: %v", err)
		}
		last = map[string]transferTaskLite{}
		for _, tk := range list {
			last[tk.ID] = tk
		}
		all := true
		for _, id := range ids {
			if tk, ok := last[id]; ok {
				if tk.Status == "error" {
					t.Fatalf("transfer %s failed: %s", tk.FileName, tk.Error)
				}
				if tk.Status != "done" && tk.Status != "canceled" {
					all = false
				} else {
					settled[id] = true
				}
			}
			// auto-dismissed done tasks are treated as settled
		}
		if all {
			return list
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("transfers not settled: %+v", last)
	return nil
}

func newIntegrationBridge(t *testing.T) *DoxBridge {
	t.Helper()
	b := newTestBridge(t)
	b.setEventSink(func(channel string, args ...any) {
		if channel != "ssh:hostKeyVerify" || len(args) == 0 {
			return
		}
		payload, ok := args[0].(map[string]any)
		if !ok {
			return
		}
		if rid, ok := payload["requestId"].(string); ok && rid != "" {
			b.ssh.AnswerHostKey(rid, "trust")
		}
	})
	return b
}

type transferTaskLite struct {
	ID          string `json:"id"`
	FileName    string `json:"fileName"`
	Status      string `json:"status"`
	Error       string `json:"error"`
	Transferred int64  `json:"transferred"`
}

func taskIDs(raw string) []string {
	var tasks []transferTaskLite
	_ = json.Unmarshal([]byte(raw), &tasks)
	ids := make([]string, 0, len(tasks))
	for _, t := range tasks {
		ids = append(ids, t.ID)
	}
	return ids
}

func saveTestSession(t *testing.T, b *DoxBridge, name, host, user, pass string) string {
	t.Helper()
	raw := mustCall(t, b, "saveSession", map[string]any{
		"name": name, "host": host, "port": 22, "username": user, "authType": "password", "password": pass,
	})
	var s struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(raw), &s); err != nil || s.ID == "" {
		t.Fatalf("saveSession: %s %v", raw, err)
	}
	return s.ID
}

func TestIntegrationSSH(t *testing.T) {
	host, user, pass := os.Getenv("DOX_TEST_HOST"), os.Getenv("DOX_TEST_USER"), os.Getenv("DOX_TEST_PASS")
	if host == "" || user == "" || pass == "" {
		t.Skip("DOX_TEST_HOST/USER/PASS not set")
	}
	b := newIntegrationBridge(t)
	savedID := saveTestSession(t, b, "itest-ssh", host, user, pass)

	idRaw := mustCall(t, b, "connectSavedSession", savedID, map[string]any{"cols": 100, "rows": 30})
	var sessID string
	if err := json.Unmarshal([]byte(idRaw), &sessID); err != nil || sessID == "" {
		t.Fatalf("connectSavedSession: %s %v", idRaw, err)
	}
	defer b.shutdown()

	homeRaw := mustCall(t, b, "sftpRealpath", sessID, ".")
	var home string
	_ = json.Unmarshal([]byte(homeRaw), &home)
	if !strings.HasPrefix(home, "/") {
		t.Fatalf("home = %q", home)
	}
	root := "/tmp/dox-go-itest-" + strings.ReplaceAll(uuidString(), "-", "")[:8]
	mustCall(t, b, "sftpMkdir", sessID, root)

	// basic remote file ops
	textPath := root + "/hello.txt"
	mustCall(t, b, "sftpWriteText", sessID, textPath, "hello-remote")
	readRaw := mustCall(t, b, "sftpReadText", sessID, textPath)
	var content struct {
		Content string `json:"content"`
	}
	_ = json.Unmarshal([]byte(readRaw), &content)
	if content.Content != "hello-remote" {
		t.Fatalf("readText = %q", readRaw)
	}
	renamed := root + "/renamed.txt"
	mustCall(t, b, "sftpRename", sessID, textPath, renamed)
	if res := mustCall(t, b, "sftpStat", sessID, textPath); res != "null" {
		t.Fatalf("old path still exists: %s", res)
	}
	archRaw := mustCall(t, b, "sftpArchive", sessID, []string{renamed})
	var archivePath string
	_ = json.Unmarshal([]byte(archRaw), &archivePath)
	if !strings.HasSuffix(archivePath, ".tar.gz") {
		t.Fatalf("archive = %s", archRaw)
	}
	if res := mustCall(t, b, "sftpDiskUsage", sessID, root); strings.HasPrefix(res, "null") {
		t.Fatalf("diskUsage = %s", res)
	}
	listRaw := mustCall(t, b, "sftpList", sessID, root)
	if !strings.Contains(listRaw, "renamed.txt") || !strings.Contains(listRaw, ".tar.gz") {
		t.Fatalf("list = %s", listRaw)
	}

	// transfers: upload file, download back, upload folder + tar, download folder
	localDir := t.TempDir()
	localFile := filepath.Join(localDir, "up.bin")
	payload := []byte(strings.Repeat("dox-transfer-", 1000))
	if err := os.WriteFile(localFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	upRaw := mustCall(t, b, "enqueueDropped", sessID, root, []map[string]any{{"path": localFile, "name": "up.bin", "size": len(payload)}})
	waitTasksDone(t, b, taskIDs(upRaw))
	if res := mustCall(t, b, "sftpStat", sessID, root+"/up.bin"); res == "null" {
		t.Fatalf("uploaded file missing")
	}

	downDir := filepath.Join(localDir, "down")
	_ = os.MkdirAll(downDir, 0o755)
	dlRaw := mustCall(t, b, "transferDownloadTo", sessID, []map[string]any{{"remotePath": root + "/up.bin", "name": "up.bin", "isDir": false}}, downDir)
	waitTasksDone(t, b, taskIDs(dlRaw))
	got, err := os.ReadFile(filepath.Join(downDir, "up.bin"))
	if err != nil || string(got) != string(payload) {
		t.Fatalf("download mismatch err=%v len=%d", err, len(got))
	}

	// upload local folder via tar stream
	srcFolder := filepath.Join(localDir, "folder")
	_ = os.MkdirAll(filepath.Join(srcFolder, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(srcFolder, "a.txt"), []byte("AAA"), 0o644)
	_ = os.WriteFile(filepath.Join(srcFolder, "sub", "b.txt"), []byte("BBB"), 0o644)
	upDirRaw := mustCall(t, b, "enqueueDropped", sessID, root, []map[string]any{{"path": srcFolder, "name": "folder", "size": 0}})
	waitTasksDone(t, b, taskIDs(upDirRaw))
	filesRaw := mustCall(t, b, "sftpList", sessID, root+"/folder/sub")
	if !strings.Contains(filesRaw, "b.txt") {
		t.Fatalf("folder upload missing sub/b.txt: %s", filesRaw)
	}
	downDir2 := filepath.Join(localDir, "down2")
	_ = os.MkdirAll(downDir2, 0o755)
	dlDirRaw := mustCall(t, b, "transferDownloadTo", sessID, []map[string]any{{"remotePath": root + "/folder", "name": "folder", "isDir": true}}, downDir2)
	waitTasksDone(t, b, taskIDs(dlDirRaw))
	gotB, err := os.ReadFile(filepath.Join(downDir2, "folder", "sub", "b.txt"))
	if err != nil || string(gotB) != "BBB" {
		t.Fatalf("folder download mismatch: %v %q", err, gotB)
	}

	// server copy within same session (cp -a path)
	copyDir := root + "/copied"
	mustCall(t, b, "sftpMkdir", sessID, copyDir)
	cpRaw := mustCall(t, b, "transferServerCopy", sessID, []string{root + "/up.bin"}, sessID, copyDir, false)
	waitTasksDone(t, b, taskIDs(cpRaw))
	if res := mustCall(t, b, "sftpStat", sessID, copyDir+"/up.bin"); res == "null" {
		t.Fatalf("server copy missing")
	}

	// listeners + forwards
	if res := mustCall(t, b, "remoteListeners", sessID); !strings.Contains(res, "supported") {
		t.Fatalf("remoteListeners = %s", res)
	}
	fwRaw := mustCall(t, b, "addForward", map[string]any{
		"sessionId": sessID, "type": "local", "listenHost": "127.0.0.1", "listenPort": 45231,
		"targetHost": "127.0.0.1", "targetPort": 22,
	})
	var rule struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal([]byte(fwRaw), &rule)
	if rule.Status != "active" {
		t.Fatalf("forward = %s", fwRaw)
	}
	mustCall(t, b, "removeForward", rule.ID)

	// cleanup
	mustCall(t, b, "sftpDelete", sessID, root, true)
	if res := mustCall(t, b, "sftpStat", sessID, root); res != "null" {
		t.Fatalf("cleanup failed: %s", res)
	}
	mustCall(t, b, "disconnect", sessID)
}

func TestIntegrationContainer(t *testing.T) {
	host, user, pass := os.Getenv("DOX_TEST2_HOST"), os.Getenv("DOX_TEST2_USER"), os.Getenv("DOX_TEST2_PASS")
	if host == "" || user == "" || pass == "" {
		t.Skip("DOX_TEST2_HOST/USER/PASS not set")
	}
	b := newIntegrationBridge(t)
	savedID := saveTestSession(t, b, "itest-container", host, user, pass)
	defer b.shutdown()

	raw := mustCall(t, b, "connectTransport", savedID)
	var tID string
	if err := json.Unmarshal([]byte(raw), &tID); err != nil || tID == "" {
		t.Fatalf("connectTransport: %s %v", raw, err)
	}
	listRaw := mustCall(t, b, "listContainers", tID, nil)
	var probe struct {
		OK      bool   `json:"ok"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
		List    *struct {
			Runtime    string `json:"runtime"`
			Binary     string `json:"binary"`
			Containers []struct {
				Name  string `json:"name"`
				State string `json:"state"`
			} `json:"containers"`
		} `json:"list"`
	}
	if err := json.Unmarshal([]byte(listRaw), &probe); err != nil {
		t.Fatalf("listContainers parse: %v raw=%s", err, listRaw)
	}
	if !probe.OK || probe.List == nil {
		t.Fatalf("listContainers not ok: reason=%s message=%s", probe.Reason, probe.Message)
	}
	if len(probe.List.Containers) == 0 {
		t.Skip("test host has no containers")
	}
	target := ""
	for _, c := range probe.List.Containers {
		if c.State == "running" {
			target = c.Name
			break
		}
	}
	if target == "" {
		t.Skip("no running container on test host")
	}
	if res := mustCall(t, b, "containerIp", tID, target); !strings.HasPrefix(res, "null") {
		t.Logf("containerIp = %s", res)
	}
	if res := mustCall(t, b, "containerListeners", tID, target); !strings.Contains(res, "supported") {
		t.Fatalf("containerListeners = %s", res)
	}
	if res := mustCall(t, b, "containerImages", tID); !strings.Contains(res, `"ok":true`) {
		t.Logf("containerImages = %s", res)
	}
	imgRaw := mustCall(t, b, "containerImageDf", tID)
	if !strings.Contains(imgRaw, `"ok"`) {
		t.Fatalf("containerImageDf = %s", imgRaw)
	}

	// Install agent into the container (opt-in install path).
	instRaw := mustCall(t, b, "agentInstall", tID, target)
	if !strings.Contains(instRaw, `"installed":true`) {
		t.Fatalf("agentInstall = %s", instRaw)
	}
	defer func() {
		if _, err := b.Call("agentUninstall", `["`+tID+`","`+target+`"]`); err != nil {
			t.Errorf("agentUninstall: %v", err)
			return
		}
		afterRaw, err := b.Call("agentStatus", `["`+tID+`","`+target+`",true]`)
		if err != nil {
			t.Errorf("agentStatus after uninstall: %v", err)
			return
		}
		if strings.Contains(afterRaw, `"installed":true`) {
			t.Errorf("agent still installed after uninstall: %s", afterRaw)
		}
	}()
	stRaw := mustCall(t, b, "agentStatus", tID, target, true)
	if !strings.Contains(stRaw, `"installed":true`) {
		t.Fatalf("agentStatus = %s", stRaw)
	}

	// Remove leftovers from any earlier failed run of this test (exact prefix only).
	tmpRaw := mustCall(t, b, "sftpList", tID, "/tmp", target)
	var tmpEntries []struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if json.Unmarshal([]byte(tmpRaw), &tmpEntries) == nil {
		for _, e := range tmpEntries {
			if strings.HasPrefix(e.Name, "dox-go-itest-") && e.Path != "" {
				payload, _ := json.Marshal([]any{tID, e.Path, true, target})
				_, _ = b.Call("sftpDelete", string(payload))
			}
		}
	}

	root := "/tmp/dox-go-itest-" + strings.ReplaceAll(uuidString(), "-", "")[:8]
	mustCall(t, b, "sftpMkdir", tID, root, target)
	mustCall(t, b, "sftpWriteText", tID, root+"/c.txt", "container-hello", nil, target)
	var rc struct {
		Content string `json:"content"`
	}
	_ = json.Unmarshal([]byte(mustCall(t, b, "sftpReadText", tID, root+"/c.txt", target)), &rc)
	if rc.Content != "container-hello" {
		t.Fatalf("container readText = %q", rc.Content)
	}
	listing := mustCall(t, b, "sftpList", tID, root, target)
	if !strings.Contains(listing, "c.txt") {
		t.Fatalf("container list = %s", listing)
	}
	// agent protocol: stats call allowed via whitelist
	if res := mustCall(t, b, "agentCall", tID, target, "net_conns", map[string]any{}); !strings.Contains(res, "connections") && !strings.HasPrefix(res, "{") {
		t.Logf("net_conns = %.120s", res)
	}
	procRaw := mustCall(t, b, "procList", tID, target)
	if !strings.Contains(procRaw, `"via":"agent"`) {
		t.Fatalf("procList = %s", procRaw)
	}
	if _, err := b.Call("agentWatchStats", `["`+tID+`","`+target+`"]`); err != nil {
		t.Fatalf("watchStats: %v", err)
	}
	mustCall(t, b, "agentUnwatchStats", tID, target)

	// container upload/download via the relay path
	localDir := t.TempDir()
	localFile := filepath.Join(localDir, "c-up.txt")
	_ = os.WriteFile(localFile, []byte("container-upload-payload"), 0o644)
	upRaw2 := mustCall(t, b, "enqueueDropped", tID, root, []map[string]any{{"path": localFile, "name": "c-up.txt", "size": 24}}, target)
	waitTasksDone(t, b, taskIDs(upRaw2))
	verifyRaw := mustCall(t, b, "sftpReadText", tID, root+"/c-up.txt", target)
	var vrc struct {
		Content string `json:"content"`
	}
	_ = json.Unmarshal([]byte(verifyRaw), &vrc)
	if vrc.Content != "container-upload-payload" {
		t.Fatalf("container upload content = %q raw=%s", vrc.Content, verifyRaw)
	}
	dlFile := filepath.Join(localDir, "c-down.txt")
	task, err := b.enqueueContainerDownload(tID, target, root+"/c-up.txt", dlFile)
	if err != nil {
		t.Fatalf("enqueueContainerDownload: %v", err)
	}
	waitTasksDone(t, b, []string{task.ID})
	dlGot, err := os.ReadFile(dlFile)
	if err != nil || string(dlGot) != "container-upload-payload" {
		t.Fatalf("container download mismatch: %v %q", err, dlGot)
	}

	mustCall(t, b, "sftpDelete", tID, root, true, target)
	// connectContainer when a shell exists
	shell, err := b.ct.ContainerShell(tID, target, nil)
	if err == nil && shell != "" {
		cidRaw := mustCall(t, b, "connectContainer", tID, target, map[string]any{"cols": 100, "rows": 30}, nil)
		var cid string
		_ = json.Unmarshal([]byte(cidRaw), &cid)
		if !strings.HasPrefix(cid, "container-") {
			t.Fatalf("connectContainer = %s", cidRaw)
		}
		mustCall(t, b, "input", cid, map[string]string{"__type": "bytes", "data": base64.StdEncoding.EncodeToString([]byte("exit\r"))})
		mustCall(t, b, "disconnect", cid)
	}
}
