// Package web — веб-интерфейс менеджера, встроенный в бинарник.
package web

import "embed"

//go:embed index.html projects.js
var FS embed.FS
