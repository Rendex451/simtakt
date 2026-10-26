// Package web — веб-интерфейс менеджера, встроенный в бинарник.
package web

import "embed"

//go:embed index.html
var FS embed.FS
