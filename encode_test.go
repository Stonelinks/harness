package harness

import (
	"encoding/base64"
	"strings"
)

// encodeLikeGitHub is base64 in 60-column lines, as the contents API returns it.
func encodeLikeGitHub(data []byte) string {
	enc := base64.StdEncoding.EncodeToString(data)
	var b strings.Builder
	for len(enc) > 60 {
		b.WriteString(enc[:60] + "\n")
		enc = enc[60:]
	}
	return b.String() + enc + "\n"
}
