package podspec

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Скрипт fetch прогоняется в образе rclone против S3 из S3_TEST_ENDPOINT:
// тома пода — каталоги на хосте, смонтированные по тем же путям.
type fetchEnv struct {
	t        *testing.T
	endpoint string
	image    string
	root     string
}

func newFetchEnv(t *testing.T) *fetchEnv {
	t.Helper()
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("set S3_TEST_ENDPOINT to run fetch container tests")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is required for fetch container tests")
	}
	image := os.Getenv("RCLONE_TEST_IMAGE")
	if image == "" {
		image = "rclone/rclone:1.75.2"
	}
	e := &fetchEnv{t: t, endpoint: endpoint, image: image, root: t.TempDir()}
	for _, d := range []string{"assets", "snapshots", "kit", "code", "resume", "output"} {
		if err := os.Mkdir(filepath.Join(e.root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Контейнер пишет от root: перед удалением TempDir файлы возвращаются
	// пользователю теста.
	t.Cleanup(func() {
		_, _ = e.run(fmt.Sprintf("chown -R %d:%d /cache/assets /snapshots /cache/kit /workspace/code /resume /output", os.Getuid(), os.Getgid()))
	})
	if out, err := e.run("rclone mkdir s3:assets && rclone mkdir s3:snapshots"); err != nil {
		t.Fatalf("create buckets: %v\n%s", err, out)
	}
	return e
}

func (e *fetchEnv) run(script string, extraEnv ...string) (string, error) {
	ak, sk := os.Getenv("S3_TEST_ACCESS_KEY"), os.Getenv("S3_TEST_SECRET_KEY")
	if ak == "" {
		ak, sk = "any", "any"
	}
	env := append([]string{
		"RCLONE_CONFIG_S3_TYPE=s3",
		"RCLONE_CONFIG_S3_PROVIDER=SeaweedFS",
		"RCLONE_CONFIG_S3_ENDPOINT=" + e.endpoint,
		"RCLONE_CONFIG_S3_ACCESS_KEY_ID=" + ak,
		"RCLONE_CONFIG_S3_SECRET_ACCESS_KEY=" + sk,
	}, extraEnv...)
	args := []string{"run", "--rm", "--network", "host",
		"-v", filepath.Join(e.root, "assets") + ":/cache/assets",
		"-v", filepath.Join(e.root, "snapshots") + ":/snapshots",
		"-v", filepath.Join(e.root, "kit") + ":/cache/kit",
		"-v", filepath.Join(e.root, "code") + ":/workspace/code",
		"-v", filepath.Join(e.root, "resume") + ":/resume",
		"-v", filepath.Join(e.root, "output") + ":/output",
	}
	for _, v := range env {
		args = append(args, "-e", v)
	}
	args = append(args, "--entrypoint", "/bin/sh", e.image, "-c", script)
	out, err := exec.Command("docker", args...).CombinedOutput()
	return string(out), err
}

func (e *fetchEnv) put(remote, content string) {
	e.t.Helper()
	if out, err := e.run(fmt.Sprintf("printf %%s %s | rclone rcat %s", shellQuote(content), shellQuote(remote))); err != nil {
		e.t.Fatalf("put %s: %v\n%s", remote, err, out)
	}
}

func (e *fetchEnv) path(p string) string { return filepath.Join(e.root, p) }

func uniquePrefix() string {
	return fmt.Sprintf("fetch-test-%d", time.Now().UnixNano())
}

func TestFetchScript_container(t *testing.T) {
	e := newFetchEnv(t)
	tag := uniquePrefix()
	sid := tag + "-snap"
	e.put("s3:assets/"+tag+"/robot/a.usd", "a")
	e.put("s3:assets/"+tag+"/robot/meshes/b.usd", "b")
	e.put("s3:snapshots/"+sid+"/config.json", `{"scene":"warehouse"}`)

	// Файл, которого нет в S3, sync удаляет из кэша ноды.
	stale := e.path("assets/" + tag + "/robot/stale.usd")
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	if out, err := e.run(FetchScript(1234, []string{tag + "/robot/"}, sid, false)); err != nil {
		t.Fatalf("fetch: %v\n%s", err, out)
	}

	for p, want := range map[string]string{
		"assets/" + tag + "/robot/a.usd":        "a",
		"assets/" + tag + "/robot/meshes/b.usd": "b",
		"snapshots/" + sid + "/config.json":     `{"scene":"warehouse"}`,
	} {
		got, err := os.ReadFile(e.path(p))
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale file is kept in the cache: %v", err)
	}
	if _, err := os.Stat(e.path("assets/.aura-sync.lock")); err != nil {
		t.Errorf("lock file: %v", err)
	}
	fi, err := os.Stat(e.path("kit"))
	if err != nil {
		t.Fatal(err)
	}
	if st := fi.Sys().(*syscall.Stat_t); st.Uid != 1234 || st.Gid != 1234 {
		t.Errorf("kit cache owner = %d:%d, want 1234:1234", st.Uid, st.Gid)
	}
}

// Два пода на одной ноде синхронизируют один префикс одновременно.
func TestFetchScript_containerConcurrent(t *testing.T) {
	e := newFetchEnv(t)
	tag := uniquePrefix()
	for i := range 20 {
		e.put(fmt.Sprintf("s3:assets/%s/f%02d.usd", tag, i), strings.Repeat("x", 1<<16))
	}

	script := FetchScript(1234, []string{tag + "/"}, "", false)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	outs := make([]string, 2)
	for i := range 2 {
		wg.Go(func() { outs[i], errs[i] = e.run(script) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("fetch %d: %v\n%s", i, err, outs[i])
		}
	}
	entries, err := os.ReadDir(e.path("assets/" + tag))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 20 {
		t.Errorf("cache has %d files, want 20", len(entries))
	}
}

func TestFetchScript_containerS3Unavailable(t *testing.T) {
	e := newFetchEnv(t)
	out, err := e.run(FetchScript(1234, []string{"g1_29dof/"}, "", false),
		"RCLONE_CONFIG_S3_ENDPOINT=http://127.0.0.1:1",
		"RCLONE_RETRIES=1", "RCLONE_LOW_LEVEL_RETRIES=1", "RCLONE_CONTIMEOUT=2s")
	if err == nil {
		t.Fatalf("fetch with unreachable S3 succeeded:\n%s", out)
	}
}

func TestFetchScript_containerRequiredSnapshotFiles(t *testing.T) {
	e := newFetchEnv(t)
	for _, tt := range []struct {
		name     string
		hasScene bool
		files    map[string]string
		ok       bool
	}{
		{"missing config", false, nil, false},
		{"empty config", false, map[string]string{"config.json": ""}, false},
		{"config only", false, map[string]string{"config.json": "{}"}, true},
		{"missing scene", true, map[string]string{"config.json": "{}"}, false},
		{"empty scene", true, map[string]string{"config.json": "{}", "scene.usd": ""}, false},
		{"scene", true, map[string]string{"config.json": "{}", "scene.usd": "#usda 1.0"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sid := uniquePrefix()
			for key, body := range tt.files {
				e.put("s3:snapshots/"+sid+"/"+key, body)
			}
			out, err := e.run(FetchScript(1234, nil, sid, tt.hasScene))
			if (err == nil) != tt.ok {
				t.Fatalf("fetch success = %v, want %v: %s", err == nil, tt.ok, out)
			}
		})
	}
}

func TestFetchScript_overlappingPrefixesShareLock(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock is required")
	}
	root := t.TempDir()
	for _, name := range []string{"assets", "kit", "snapshots", "bin"} {
		if err := os.Mkdir(filepath.Join(root, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{"chown": "#!/bin/sh\nexit 0\n", "rclone": "#!/bin/sh\necho SYNC_RAN\n"} {
		if err := os.WriteFile(filepath.Join(root, "bin", name), []byte(body), 0755); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := os.OpenFile(filepath.Join(root, "assets", ".aura-sync.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"robot/", "robot/meshes/"} {
		script := FetchScript(1234, []string{prefix}, "", false)
		script = strings.NewReplacer("/cache/assets", filepath.Join(root, "assets"), "/cache/kit", filepath.Join(root, "kit"), "/snapshots", filepath.Join(root, "snapshots"), "flock ", "flock -n ").Replace(script)
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+filepath.Join(root, "bin")+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err == nil || strings.Contains(string(out), "SYNC_RAN") {
			t.Errorf("%s bypassed cache lock: %v, %s", prefix, err, out)
		}
	}
}
