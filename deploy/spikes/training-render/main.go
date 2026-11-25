// training-render печатает Job из того же построителя, что использует менеджер.
// Это вспомогательный рендерер стенда, не пользовательский CLI SimTakt.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"simtakt/internal/k8s/podspec"
)

func main() {
	var s podspec.Training
	var assets, datasets string
	flag.StringVar(&s.Namespace, "namespace", "aura", "namespace стенда")
	flag.StringVar(&s.ID, "id", "", "8 hex-символов, уникальный ID проверки")
	flag.StringVar(&s.Name, "name", "checkpoint-spike", "имя проверки")
	flag.StringVar(&s.Node, "node", "", "GPU-нода")
	flag.StringVar(&s.GPUUUID, "gpu", "", "UUID карты")
	flag.IntVar(&s.GPUIndex, "gpu-index", 0, "индекс карты на ноде")
	flag.StringVar(&s.CodeSHA256, "code-sha256", "", "хэш доверенного тестового архива code/<sha>.tar.gz")
	flag.StringVar(&s.Image, "image", "nvcr.io/nvidia/isaac-lab:2.3.2", "образ, уже импортированный на ноду")
	flag.StringVar(&s.RcloneImage, "rclone-image", "rclone/rclone:1.75.2", "образ rclone")
	flag.StringVar(&s.ResumeFrom, "resume-from", "", "ID прошлого checkpoint-spike с полной выгрузкой")
	flag.StringVar(&assets, "assets", "", "префиксы ассетов через запятую")
	flag.StringVar(&datasets, "datasets", "", "префиксы датасетов через запятую")
	flag.Int64Var(&s.GraceSeconds, "grace", podspec.DefaultJobGrace, "общий grace обучения и финальной выгрузки")
	flag.Parse()
	s.Env = "dev"
	s.Owner = "spike"
	s.CreatedAt = time.Now()
	if assets != "" {
		s.Assets = strings.Split(assets, ",")
	}
	if datasets != "" {
		s.Datasets = strings.Split(datasets, ",")
	}
	s.Command = flag.Args()
	if len(s.Command) == 0 {
		s.Command = []string{"python", "/workspace/code/train.py", "--seconds", "600", "--simulation-app"}
	}
	j, err := podspec.TrainingJob(s)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(j); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
