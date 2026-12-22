package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func engine(t *testing.T) *Engine {
	t.Helper()
	e, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	return e
}
func TestBackupRestoreAndRetention(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not installed")
	}
	e := engine(t)
	e.run = func(ctx context.Context, dest io.Writer, name string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Stderr = os.Stderr
		if dest != nil {
			cmd.Stdout = dest
			return nil, cmd.Run()
		}
		return cmd.Output()
	}
	base := t.TempDir()
	repository := filepath.Join(base, "repository")
	if parent := os.Getenv("PANASMS_TEST_REPOSITORY_PARENT"); parent != "" {
		var err error
		repository, err = os.MkdirTemp(parent, "panasms-test-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(repository) })
	}
	source := filepath.Join(base, "files")
	os.Mkdir(repository, 0700)
	os.Mkdir(source, 0700)
	name := "hello [world]*.txt"
	expected := []byte("version one\n")
	os.WriteFile(filepath.Join(source, name), expected, 0640)
	r, err := e.AddRepository(context.Background(), RepositoryRequest{Name: "Test", Path: repository, Password: "test-encryption-password", Create: true})
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.SavePlan(Plan{Name: "Test", Repository: r.ID, Sources: []Source{{Kind: "files", Path: source}}, KeepLast: 1})
	if err != nil {
		t.Fatal(err)
	}
	j, err := e.Start(JobRequest{Kind: "backup", Plan: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	j = waitJob(t, e, j.ID)
	if j.Status != "succeeded" {
		t.Fatal(j)
	}
	restore, err := e.Start(JobRequest{Kind: "restore", Repository: r.ID, Snapshot: j.Snapshot, Path: filepath.Join(source, name)})
	if err != nil {
		t.Fatal(err)
	}
	restore = waitJob(t, e, restore.ID)
	if restore.Status != "succeeded" {
		t.Fatal(restore)
	}
	got, err := os.ReadFile(filepath.Join(restore.Destination, source, name))
	if err != nil || string(got) != string(expected) {
		t.Fatalf("restore: %q %v", got, err)
	}
	os.WriteFile(filepath.Join(source, name), []byte("version two"), 0640)
	j, err = e.Start(JobRequest{Kind: "backup", Plan: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	j = waitJob(t, e, j.ID)
	if j.Status != "succeeded" {
		t.Fatal(j)
	}
	raw, err := e.query(context.Background(), r.ID, "snapshots")
	if err != nil {
		t.Fatal(err)
	}
	var snapshots []any
	if json.Unmarshal(raw, &snapshots) != nil || len(snapshots) != 1 {
		t.Fatalf("retention: %s", raw)
	}
	check, err := e.Start(JobRequest{Kind: "check", Repository: r.ID})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, e, check.ID); got.Status != "succeeded" {
		t.Fatal(got)
	}
	imported, err := New(filepath.Join(t.TempDir(), "imported"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = imported.AddRepository(context.Background(), RepositoryRequest{Name: "Imported", Path: repository, Password: "test-encryption-password"})
	if err != nil {
		t.Fatal(err)
	}
}
func waitJob(t *testing.T, e *Engine, id string) Job {
	t.Helper()
	until := time.Now().Add(40 * time.Second)
	for time.Now().Before(until) {
		for _, j := range e.State().Jobs {
			if j.ID == id && j.Status != "running" {
				return j
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("job timed out")
	return Job{}
}
func TestMountLossNeverInvokesRestic(t *testing.T) {
	e := engine(t)
	path := t.TempDir()
	e.mount = func(string) (string, error) { return "replacement", nil }
	e.run = func(context.Context, io.Writer, string, ...string) ([]byte, error) {
		t.Fatal("must not run")
		return nil, nil
	}
	_, err := e.restic(context.Background(), Repository{Path: path, Mount: "original"}, nil, "backup", "x")
	if err == nil {
		t.Fatal("replacement accepted")
	}
}
func TestPlanRejectsOverlapAndSymlinks(t *testing.T) {
	e := engine(t)
	base := t.TempDir()
	source := filepath.Join(base, "source")
	os.Mkdir(source, 0700)
	repo := filepath.Join(source, "repo")
	os.Mkdir(repo, 0700)
	e.state.Repositories = []Repository{{ID: "r", Path: repo}}
	p := Plan{Name: "Test", Repository: "r", KeepLast: 1, Sources: []Source{{Kind: "files", Path: source}}}
	if _, err := e.SavePlan(p); err == nil {
		t.Fatal("overlap accepted")
	}
	link := filepath.Join(base, "link")
	os.Symlink(source, link)
	p.Sources[0].Path = link
	if _, err := e.SavePlan(p); err == nil {
		t.Fatal("symlink accepted")
	}
}
func TestRestartMarksInterruptedAndPreservesRecovery(t *testing.T) {
	e := engine(t)
	e.state.Jobs = []Job{{ID: "j", Status: "running"}}
	e.state.Recovery = []string{"container-id"}
	if err := e.save(); err != nil {
		t.Fatal(err)
	}
	next, err := New(e.root)
	if err != nil {
		t.Fatal(err)
	}
	if next.State().Jobs[0].Status != "interrupted" || len(next.State().Recovery) != 1 {
		t.Fatal(next.State())
	}
}
func TestFailedBackupDoesNotPruneAndRestartsApps(t *testing.T) {
	e := engine(t)
	repo := t.TempDir()
	m, _ := e.mount(repo)
	r := Repository{ID: "r", Path: repo, Mount: m, RepositoryID: strings.Repeat("a", 64)}
	e.state.Repositories = []Repository{r}
	source := t.TempDir()
	sm, _ := e.mount(source)
	p := Plan{ID: "p", Sources: []Source{{Kind: "files", Path: source, Mount: sm}}, KeepLast: 1}
	e.state.Recovery = []string{"was-running"}
	restarted := false
	e.run = func(_ context.Context, _ io.Writer, name string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "forget") {
			t.Fatal("retention after failure")
		}
		if name == "docker" {
			restarted = true
			return nil, nil
		}
		return nil, errors.New("incomplete backup")
	}
	if err := e.backup(context.Background(), Job{ID: "j"}, p, r); err == nil {
		t.Fatal("incomplete success")
	}
	if !restarted {
		t.Fatal("app not restarted")
	}
}

func TestApplicationBackupFollowsOnlyVerifiedService(t *testing.T) {
	tests := []struct {
		name        string
		change      string
		expectError bool
	}{
		{name: "recreated service"},
		{name: "mount inventory reordered", change: "mountOrder"},
		{name: "different project with same name", change: "project", expectError: true},
		{name: "duplicate replica", change: "duplicate", expectError: true},
		{name: "different replica", change: "replica", expectError: true},
		{name: "restored copy", change: "restored", expectError: true},
		{name: "one-off container", change: "one-off", expectError: true},
		{name: "external compose project", change: "unmanaged", expectError: true},
		{name: "changed source", change: "source", expectError: true},
		{name: "changed destination", change: "destination", expectError: true},
		{name: "changed read-only mode", change: "mode", expectError: true},
		{name: "changed propagation mode", change: "propagation", expectError: true},
		{name: "changed volume name", change: "volumeName", expectError: true},
		{name: "recreated volume with same name", change: "volumeCreated", expectError: true},
		{name: "replaced filesystem", change: "filesystem", expectError: true},
		{name: "replaced mount directory", change: "inode", expectError: true},
		{name: "legacy original still present", change: "legacyPresent"},
		{name: "legacy original gone", change: "legacyGone", expectError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := engine(t)
			ctx := context.Background()
			originalID, nextID := strings.Repeat("a", 64), strings.Repeat("b", 64)
			sourcePath := t.TempDir()
			mounts := []ContainerMount{
				{Type: "bind", Source: sourcePath, Destination: "/data", RW: true, Propagation: "rprivate"},
				{Type: "volume", Name: "app-volume", Driver: "local", Source: t.TempDir(), Destination: "/config", RW: true},
			}
			labels := map[string]string{
				"com.panasms.project-id":              "project-1",
				"com.docker.compose.project":          "app",
				"com.docker.compose.service":          "web",
				"com.docker.compose.container-number": "1",
			}
			type dockerInspect struct {
				Container
				Config struct{ Labels map[string]string }
			}
			original := dockerInspect{Container: Container{ID: originalID, Name: "/app-web-1", Mounts: mounts}}
			original.Config.Labels = labels
			containers := []dockerInspect{original}
			filesystem := "original filesystem"
			e.mount = func(string) (string, error) { return filesystem, nil }
			volumeCreated := "2026-12-22T13:00:00Z"
			var exports []string
			var stopped, restarted string
			e.run = func(_ context.Context, _ io.Writer, name string, args ...string) ([]byte, error) {
				if name == "cp" {
					return nil, nil
				}
				if name != "docker" {
					t.Fatalf("unexpected command %s %v", name, args)
				}
				switch args[0] {
				case "ps":
					var ids []string
					for _, c := range containers {
						ids = append(ids, c.ID)
					}
					return []byte(strings.Join(ids, "\n")), nil
				case "inspect":
					var results []dockerInspect
					for _, ref := range args[3:] {
						for _, c := range containers {
							if c.ID == ref {
								results = append(results, c)
							}
						}
					}
					return json.Marshal(results)
				case "volume":
					return json.Marshal([]map[string]string{{
						"Name": args[2], "Driver": "local", "Mountpoint": mounts[1].Source, "CreatedAt": volumeCreated,
					}})
				case "stop":
					stopped = args[3]
					for i := range containers {
						if containers[i].ID == stopped {
							containers[i].State.Running = false
						}
					}
					return nil, nil
				case "start":
					restarted = args[1]
					return nil, nil
				case "container":
					exports = append(exports, args[2])
					return nil, nil
				case "image":
					return nil, nil
				}
				t.Fatalf("unexpected docker command %v", args)
				return nil, nil
			}
			repo := Repository{ID: "test", Path: t.TempDir()}
			e.state.Repositories = []Repository{repo}
			savedPlan, err := e.SavePlan(Plan{
				Name: "Application backup", Repository: repo.ID, KeepLast: 1, AllowDowntime: true,
				Sources: []Source{{Kind: "container", Path: originalID}},
			})
			if err != nil {
				t.Fatal(err)
			}
			stored := savedPlan.Sources[0]
			if !maps.Equal(stored.Volumes, map[string]string{sourcePath: filesystem, mounts[1].Source: filesystem}) {
				t.Fatal(stored.Volumes)
			}
			if stored.Application.Service.ProjectID != labels["com.panasms.project-id"] || stored.Application.Name != "app-web-1" {
				t.Fatal(stored.Application)
			}
			next := original
			next.ID, next.Name = nextID, "/replacement"
			next.Config.Labels = maps.Clone(labels)
			next.Mounts = slices.Clone(mounts)
			containers = []dockerInspect{next}
			switch tt.change {
			case "":
				next.State.Running = true
			case "mountOrder":
				slices.Reverse(next.Mounts)
			case "project":
				next.Config.Labels["com.panasms.project-id"] = "project-2"
			case "duplicate":
				duplicate := next
				duplicate.ID = strings.Repeat("c", 64)
				containers = append(containers, duplicate)
			case "replica":
				next.Config.Labels["com.docker.compose.container-number"] = "2"
			case "restored":
				next.Config.Labels[restoredLabel] = "true"
			case "one-off":
				next.Config.Labels["com.docker.compose.oneoff"] = "True"
			case "unmanaged":
				delete(next.Config.Labels, "com.panasms.project-id")
			case "source":
				next.Mounts[0].Source = t.TempDir()
			case "destination":
				next.Mounts[0].Destination = "/different"
			case "mode":
				next.Mounts[0].RW = false
			case "propagation":
				next.Mounts[0].Propagation = "rshared"
			case "volumeName":
				next.Mounts[1].Name = "other-volume"
			case "volumeCreated":
				volumeCreated = "2026-12-23T13:00:00Z"
			case "filesystem":
				filesystem = "replacement filesystem"
			case "inode":
				if err := os.Rename(sourcePath, sourcePath+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(sourcePath, 0700); err != nil {
					t.Fatal(err)
				}
			case "legacyPresent", "legacyGone":
				e.state.Plans[0].Sources[0] = Source{
					Kind: "container", Path: originalID,
					Volumes: map[string]string{sourcePath: filesystem, mounts[1].Source: filesystem},
				}
				if tt.change == "legacyPresent" {
					next = original
				}
			}
			containers[0] = next
			plan := e.State().Plans[0]
			_, err = e.prepare(ctx, Job{ID: "test"}, plan, repo, t.TempDir())
			if tt.expectError {
				if !errors.Is(err, errApplicationReselect) || stopped != "" || len(exports) != 0 || e.State().Plans[0].Sources[0].Path != originalID {
					t.Fatalf("unverified capture: err=%v, exports=%v, source=%v", err, exports, e.State().Plans[0].Sources[0])
				}
				return
			}
			if err != nil || len(exports) != 1 || exports[0] != next.ID {
				t.Fatalf("err=%v, exports=%v", err, exports)
			}
			if tt.change == "" {
				if stopped != next.ID || !slices.Equal(e.State().Recovery, []string{next.ID}) {
					t.Fatalf("wrong container in restart journal: stopped=%s, recovery=%v", stopped, e.State().Recovery)
				}
				if err = e.RecoverApplications(); err != nil || restarted != next.ID || len(e.State().Recovery) != 0 {
					t.Fatalf("restart failed: err=%v, restarted=%s, recovery=%v", err, restarted, e.State().Recovery)
				}
			}
			if err = e.rememberApplicationSources(plan); err != nil {
				t.Fatal(err)
			}
			reloaded, err := New(e.root)
			if err != nil {
				t.Fatal(err)
			}
			stored = reloaded.State().Plans[0].Sources[0]
			if stored.Path != next.ID || stored.Application.Name != strings.TrimPrefix(next.Name, "/") || !maps.Equal(stored.Volumes, map[string]string{sourcePath: filesystem, mounts[1].Source: filesystem}) {
				t.Fatal(stored)
			}
		})
	}
}

func TestResultPersistenceFailureOverridesReselect(t *testing.T) {
	e := &Engine{root: filepath.Join(t.TempDir(), "missing")}
	e.state.Jobs = []Job{{ID: "failed"}}
	e.finish("failed", errApplicationReselect)
	if j := e.state.Jobs[0]; j.ErrorCode != "" || !strings.Contains(j.Error, "Cannot persist") {
		t.Fatal(j)
	}
}

func TestRestoreApplicationLabels(t *testing.T) {
	labels := isolatedRestoreLabels(map[string]any{
		"com.docker.compose.project": "app",
		"com.docker.compose.service": "web",
		"com.panasms.project-id":     "project-1",
		"com.panasms.web-port":       "8080",
		restoredLabel:                "false",
		"org.example.description":    "Web app",
	})
	if !maps.Equal(labels, map[string]string{restoredLabel: "true", "org.example.description": "Web app"}) {
		t.Fatal(labels)
	}
}

func TestSQLiteOnlineBackupIncludesWAL(t *testing.T) {
	e := engine(t)
	source := filepath.Join(t.TempDir(), "source.db")
	target := filepath.Join(t.TempDir(), "copy.db")
	script := `import sqlite3,sys,subprocess
c=sqlite3.connect(sys.argv[1]);c.execute('PRAGMA journal_mode=WAL');c.execute('CREATE TABLE test (value TEXT)');c.execute("INSERT INTO test VALUES ('committed-in-wal')");c.commit()
subprocess.run(['python3','-c',sys.argv[3],sys.argv[1],sys.argv[2]],check=True)
assert sqlite3.connect(sys.argv[2]).execute('SELECT value FROM test').fetchone()[0]=='committed-in-wal'
`
	if _, err := e.run(context.Background(), nil, "python3", "-c", script, source, target, sqliteBackup); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveRejectsTraversalAndLinks(t *testing.T) {
	for _, name := range []string{"../config", "/etc/shadow", "data/xx/" + strings.Repeat("a", 64), "keys/../../etc/passwd", "locks/" + strings.Repeat("a", 64)} {
		if validRepositoryFile(name) {
			t.Fatal("accepted " + name)
		}
	}
	if !validRepositoryFile("config") || !validRepositoryFile("data/ab/ab"+strings.Repeat("0", 62)) {
		t.Fatal("valid repository path rejected")
	}
}
func TestCloudPathRejectsControlCharacters(t *testing.T) {
	for _, path := range []string{"", "/root", "../outside", "a/../b", "remote:x", "a\nsecret", "."} {
		if cloudPath(path) {
			t.Fatal(path)
		}
	}
	if !cloudPath("PaNasMs/Backups") {
		t.Fatal("valid path rejected")
	}
}
func TestRequestIdentityReconcilesCompletedJobs(t *testing.T) {
	e := engine(t)
	request := JobRequest{Kind: "check", Repository: "r", RequestID: strings.Repeat("a", 32)}
	raw, _ := json.Marshal(request)
	sum := sha256.Sum256(raw)
	e.state.Jobs = []Job{{ID: request.RequestID, Request: hex.EncodeToString(sum[:]), Status: "succeeded"}}
	got, err := e.Start(request)
	if err != nil || got.Status != "succeeded" {
		t.Fatal(got, err)
	}
	request.Kind = "restore"
	if _, err = e.Start(request); err == nil {
		t.Fatal("reused key accepted")
	}
}

func TestWorkspacePinsStorageAndRejectsSourceOverlap(t *testing.T) {
	e := engine(t)
	parent := t.TempDir()
	e.mount = func(string) (string, error) { return "disk-original", nil }
	os.Chmod(parent, 0700)
	os.Chmod(filepath.Dir(parent), 0700)
	workspace, err := e.SetWorkspace(parent)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.Path != filepath.Join(parent, "panasms-backup-work") {
		t.Fatal(workspace)
	}
	e.mount = func(string) (string, error) { return "different-disk", nil }
	if err := e.checkWorkspace(); err == nil {
		t.Fatal("disconnected disk accepted")
	}
	e.state.Plans = []Plan{{Sources: []Source{{Kind: "files", Path: parent}}}}
	if _, err := e.SetWorkspace(parent); err == nil {
		t.Fatal("recursive backup accepted")
	}
}

func TestRepositoryReconnectPreservesIdentityAndPassword(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not installed")
	}
	e := engine(t)
	dir := t.TempDir()
	original, err := e.AddRepository(context.Background(), RepositoryRequest{Name: "Original", Path: dir, Provider: "local", Password: "original-password", Create: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.AddRepository(context.Background(), RepositoryRequest{ID: original.ID, Name: "Changed", Path: dir, Provider: "local", Password: "wrong-password"})
	if err == nil {
		t.Fatal("wrong password accepted")
	}
	if _, err = e.query(context.Background(), original.ID, "snapshots"); err != nil {
		t.Fatalf("failed reconnect damaged original key: %v", err)
	}
	updated, err := e.AddRepository(context.Background(), RepositoryRequest{ID: original.ID, Name: "Changed", Path: dir, Provider: "local", Password: "original-password"})
	if err != nil || updated.ID != original.ID || len(e.State().Repositories) != 1 {
		t.Fatalf("%+v %v", updated, err)
	}
}

func TestWorkspaceRejectsSharedWritableParent(t *testing.T) {
	e := engine(t)
	parent := t.TempDir()
	if err := os.Chmod(parent, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetWorkspace(parent); err == nil {
		t.Fatal("shared parent could replace private staging directory")
	}
}

func TestConcurrentBrowserReadsWaitForEachOther(t *testing.T) {
	e := engine(t)
	e.state.Repositories = []Repository{{ID: "test", Path: t.TempDir(), Mount: "test"}}
	e.mount = func(string) (string, error) { return "test", nil }
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	e.run = func(context.Context, io.Writer, string, ...string) ([]byte, error) {
		entered <- struct{}{}
		<-release
		return []byte("[]"), nil
	}
	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() { _, err := e.query(context.Background(), "test", "snapshots"); first <- err }()
	<-entered
	go func() { _, err := e.query(context.Background(), "test", "ls", strings.Repeat("a", 64)); second <- err }()
	var early bool
	var secondErr error
	select {
	case secondErr = <-second:
		early = true
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	firstErr := <-first
	if !early {
		secondErr = <-second
	}
	if early || firstErr != nil || secondErr != nil {
		t.Fatalf("concurrent reads: early=%v first=%v second=%v", early, firstErr, secondErr)
	}
	e.mu.Lock()
	e.busy = true
	e.mu.Unlock()
	if _, err := e.query(context.Background(), "test", "snapshots"); err == nil {
		t.Fatal("read must still reject an active backup job")
	}
}

func TestClearTaskHistoryPreservesRecordsAndActiveWork(t *testing.T) {
	e := engine(t)
	request := JobRequest{RequestID: strings.Repeat("a", 32), Kind: "check", Repository: "repo"}
	raw, _ := json.Marshal(request)
	digest := sha256.Sum256(raw)
	e.state.Repositories = []Repository{{ID: "repo", Name: "Keep repository"}}
	e.state.Plans = []Plan{{ID: "plan", Enabled: true}}
	e.state.Jobs = []Job{
		{ID: request.RequestID, Request: hex.EncodeToString(digest[:]), Status: "succeeded", Destination: "/retained/restore", File: "file.txt"},
		{ID: "failed", Status: "failed"}, {ID: "cancelled", Status: "cancelled"}, {ID: "interrupted", Status: "interrupted"},
		{ID: "active", Status: "running"}, {ID: "future", Status: "queued"},
	}
	if err := e.save(); err != nil {
		t.Fatal(err)
	}
	n, err := e.ClearTaskHistory()
	if err != nil || n != 4 {
		t.Fatalf("clear: %d %v", n, err)
	}
	s := e.State()
	if len(s.Jobs) != 6 || len(s.Repositories) != 1 || len(s.Plans) != 1 || !s.Plans[0].Enabled {
		t.Fatal(s)
	}
	for i, j := range s.Jobs {
		if j.Dismissed != (i < 4) {
			t.Fatal(j)
		}
	}
	if s.Jobs[0].Destination != "/retained/restore" || s.Jobs[0].File != "file.txt" {
		t.Fatal(s.Jobs[0])
	}
	if n, err = e.ClearTaskHistory(); err != nil || n != 0 {
		t.Fatalf("repeat: %d %v", n, err)
	}
	replay, err := e.Start(request)
	if err != nil || replay.ID != request.RequestID || !replay.Dismissed || e.busy {
		t.Fatalf("replayed operation: %+v %v", replay, err)
	}
	reloaded, err := New(e.root)
	if err != nil || !reloaded.State().Jobs[0].Dismissed {
		t.Fatalf("reload: %v", err)
	}
}

func TestClearTaskHistoryRetainsRecoveryAndRollsBackOnWriteFailure(t *testing.T) {
	e := engine(t)
	e.state.Jobs = []Job{{ID: "failed", Status: "failed"}}
	e.state.Recovery = []string{"container-needs-recovery"}
	if n, err := e.ClearTaskHistory(); n != 0 || err != nil || e.State().Jobs[0].Dismissed {
		t.Fatalf("recovery: %d %v", n, err)
	}
	e.state.Recovery = nil
	e.root = filepath.Join(e.root, "missing")
	if _, err := e.ClearTaskHistory(); err == nil {
		t.Fatal("write failure not returned")
	}
	if e.State().Jobs[0].Dismissed {
		t.Fatal("failed save hid the task")
	}
}

func TestGithubMediaTypes(t *testing.T) {
	for _, tc := range []struct {
		method              string
		binary              bool
		accept, contentType string
	}{
		{http.MethodPost, true, "application/vnd.github+json", "application/octet-stream"},
		{http.MethodGet, true, "application/octet-stream", ""},
		{http.MethodPost, false, "application/vnd.github+json", "application/json"},
		{http.MethodGet, false, "application/vnd.github+json", ""},
	} {
		var body io.Reader
		if tc.method == http.MethodPost {
			body = strings.NewReader("payload")
		}
		req, err := http.NewRequest(tc.method, "https://example.invalid", body)
		if err != nil {
			t.Fatal(err)
		}
		setGithubMediaTypes(req, tc.binary)
		if req.Header.Get("Accept") != tc.accept || req.Header.Get("Content-Type") != tc.contentType {
			t.Errorf("%s binary=%t: %v", tc.method, tc.binary, req.Header)
		}
	}
}
