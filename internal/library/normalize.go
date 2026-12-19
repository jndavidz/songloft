package library

import (
	"strings"

	"golang.org/x/text/width"
)

// NormalizeText 规整化用于同名匹配的文本：全半角折叠、去首尾/连续空白、大小写统一。
func NormalizeText(s string) string {
	s = width.Fold.String(s)
	fields := strings.Fields(s)
	return strings.ToLower(strings.Join(fields, " "))
}
