package podspec

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

func codeArchive(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	code := []byte("print('training fixture')\n")
	if err := tw.WriteHeader(&tar.Header{Name: "train.py", Mode: 0644, Size: int64(len(code)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(code); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestTrainingUpload_container(t *testing.T) {
	e := newFetchEnv(t)
	if out, err := e.run("rclone mkdir s3:runs"); err != nil {
		t.Fatalf("bucket: %v %s", err, out)
	}
	script, err := os.ReadFile("../../../scripts/train-upload")
	if err != nil {
		t.Fatal(err)
	}
	id := "cafe1234"
	command := "set -eu\nmkdir -p /output/.aura\nprintf checkpoint > /output/checkpoint.pt\nprintf forged > /output/.aura/user-marker\n" +
		"/bin/sh -c " + shellQuote(string(script)) + " &\nuploader=$!\n" +
		"for i in $(seq 1 50); do test ! -f /tmp/aura-upload-ready || break; sleep 0.1; done\n" +
		"test -f /tmp/aura-upload-ready\nkill -TERM \"$uploader\"\nwait \"$uploader\""
	if out, err := e.run(command, "AURA_JOB_ID="+id, "AURA_POD_UID=upload-test-pod"); err != nil {
		t.Fatalf("upload: %v\n%s", err, out)
	}
	out, err := e.run("rclone -q cat s3:runs/" + id + "/.aura/complete.json")
	if err != nil {
		t.Fatalf("marker: %v %s", err, out)
	}
	var marker struct {
		Version int    `json:"version"`
		JobID   string `json:"job_id"`
		PodUID  string `json:"pod_uid"`
	}
	if err := json.Unmarshal([]byte(out), &marker); err != nil || marker.Version != 1 || marker.JobID != id || marker.PodUID != "upload-test-pod" {
		t.Fatalf("marker: %s %v", out, err)
	}
	out, err = e.run("rclone -q cat s3:runs/" + id + "/checkpoint.pt")
	if err != nil || out != "checkpoint" {
		t.Fatalf("checkpoint %q %v", out, err)
	}
	out, err = e.run("rclone -q lsf s3:runs/" + id + "/.aura/")
	if err != nil || strings.Contains(out, "user-marker") || !strings.Contains(out, "complete.json") {
		t.Fatalf("service keys: %q %v", out, err)
	}
}

func TestTrainingFetch_container(t *testing.T) {
	e := newFetchEnv(t)
	if out, err := e.run("rclone mkdir s3:code && rclone mkdir s3:runs"); err != nil {
		t.Fatalf("buckets: %v\n%s", err, out)
	}
	archive := codeArchive(t)
	s := baseTraining()
	s.CodeSHA256 = fmt.Sprintf("%x", sha256.Sum256(archive))
	tag := uniquePrefix()
	s.Assets = []string{tag + "/robot/"}
	s.Datasets = []string{tag + "/data/"}
	s.ResumeFrom = "cafebabe"
	if err := os.WriteFile(e.path("snapshots/code.tar.gz"), archive, 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := e.run("rclone copyto /snapshots/code.tar.gz s3:code/" + s.CodeSHA256 + ".tar.gz"); err != nil {
		t.Fatalf("upload code: %v\n%s", err, out)
	}
	e.put("s3:assets/"+tag+"/robot/robot.usd", "robot")
	e.put("s3:assets/"+tag+"/data/observations.json", "[]")
	e.put("s3:runs/cafebabe/.aura/complete.json", `{"version":1,"job_id":"cafebabe","pod_uid":"old-pod"}`)
	e.put("s3:runs/cafebabe/checkpoint.json", `{"step":7}`)
	if out, err := e.run(TrainingFetchScript(s)); err != nil {
		t.Fatalf("fetch: %v\n%s", err, out)
	}
	for path, want := range map[string]string{
		"code/train.py":                             "print('training fixture')\n",
		"assets/" + tag + "/robot/robot.usd":        "robot",
		"assets/" + tag + "/data/observations.json": "[]",
		"resume/checkpoint.json":                    `{"step":7}`,
	} {
		got, err := os.ReadFile(e.path(path))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", path, got, err)
		}
	}
	if _, err := os.Stat(e.path("resume/.aura/complete.json")); !os.IsNotExist(err) {
		t.Errorf("service marker copied into resume: %v", err)
	}
	// Объект с тем же ключом, но другим содержимым не должен распаковываться.
	e.put("s3:code/"+s.CodeSHA256+".tar.gz", "changed archive")
	if out, err := e.run(TrainingFetchScript(s)); err == nil || !strings.Contains(out, "FAILED") {
		t.Errorf("changed code accepted: %v\n%s", err, out)
	}
}
