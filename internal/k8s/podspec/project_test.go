package podspec

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestPinnedInputIsolation(t *testing.T) {
	id := strings.Repeat("a", 32)
	if inputCachePath(id) == inputCachePath("") {
		t.Fatal("project and mutable cache overlap")
	}
	commands := strings.Join(pinnedInputCommands(id), "\n")
	if !strings.Contains(commands, "s3:code/inputs/"+id) || !strings.Contains(commands, "--exclude '/.aura-sync.lock'") {
		t.Fatal(commands)
	}
	fetch := TrainingFetchScript(Training{CodeSHA256: strings.Repeat("b", 64), InputSnapshot: id, Assets: []string{"original/"}})
	if strings.Contains(fetch, "s3:assets/original") || !strings.Contains(fetch, "s3:code/inputs/"+id) {
		t.Fatal(fetch)
	}
	session := sessionFetchScript(Session{IsaacSimUID: 1000, InputSnapshot: id, Assets: []string{"original/"}})
	if strings.Contains(session, "s3:assets/original") || !strings.Contains(session, "s3:code/inputs/"+id) {
		t.Fatal(session)
	}
}

func TestPinnedInputFetchContainer(t *testing.T) {
	e := newFetchEnv(t)
	snapshot := fmt.Sprintf("%032x", time.Now().UnixNano())
	if out, err := e.run("rclone mkdir s3:code"); err != nil {
		t.Fatalf("create code bucket: %v %s", err, out)
	}
	e.put("s3:code/inputs/"+snapshot+"/.aura-inputs.json", "[]")
	e.put("s3:code/inputs/"+snapshot+"/nvidia/robot.usd", "pinned")
	if out, err := e.run(strings.Join(pinnedInputCommands(snapshot), "\n")); err != nil {
		t.Fatalf("fetch pinned inputs: %v %s", err, out)
	}
	verify := `test -f /cache/assets/.aura-sync.lock && test -s /cache/assets/.aura-inputs.json && test "$(cat /cache/assets/nvidia/robot.usd)" = pinned`
	if out, err := e.run(verify); err != nil {
		t.Fatalf("verify pinned inputs: %v %s", err, out)
	}
}

func TestProjectTrainingMetadata(t *testing.T) {
	s := baseTraining()
	s.ProjectID = strings.Repeat("a", 32)
	s.ProjectVersion = strings.Repeat("b", 32)
	s.InputSnapshot = strings.Repeat("c", 32)
	s.SecretRefs = map[string]SecretRef{"API_KEY": {Name: "project-key", Key: "api"}}
	j, err := TrainingJob(s)
	if err != nil {
		t.Fatal(err)
	}
	fetch := j.Spec.Template.Spec.InitContainers[0].Args[0]
	if !strings.Contains(fetch, "s3:code/projects/"+s.ProjectVersion+"/aura.yaml") {
		t.Fatal(fetch)
	}
	foundVersion, foundSecret := false, false
	for _, env := range j.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "AURA_PROJECT_VERSION" && env.Value == s.ProjectVersion {
			foundVersion = true
		}
		if env.Name == "API_KEY" && env.ValueFrom != nil && env.ValueFrom.SecretKeyRef.Name == "project-key" {
			foundSecret = true
		}
	}
	if !foundVersion || !foundSecret {
		t.Fatal("missing project metadata or secret reference")
	}
	s.SecretRefs = map[string]SecretRef{"PATH": {Name: "project-key", Key: "api"}}
	if _, err := TrainingJob(s); err == nil {
		t.Fatal("reserved secret variable accepted")
	}
}
