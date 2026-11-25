// Package web — веб-интерфейс менеджера, встроенный в бинарник.
package web

import "embed"

//go:embed index.html projects.js simtakt.css workspace.js
var FS embed.FS
