// Package examples содержит шаблоны проектов и адаптеры воспроизведения.
package examples

import "embed"

//go:embed jobs/cartpole/train.py jobs/cartpole/play_in_sim.py jobs/cartpole/aura.yaml
var Files embed.FS
