package notify

import (
	"path/filepath"
	"strings"
)

// remapDir turns a directory as this process sees it, under local, into one as a media server
// sees it, under remote, with a trailing separator. With either of them empty, or a directory
// that isn't under local, the path is left as it was. The prefixes are compared with trailing
// separators too, so /data/tv doesn't claim /data/tvold. A remote directory written with
// backslashes (a server on Windows) gets backslashes for the rest of the path as well.
func remapDir(dir, local, remote string) string {
	dir = filepath.ToSlash(filepath.Clean(dir)) + "/"
	if remote == "" || local == "" {
		return dir
	}
	rest, ok := strings.CutPrefix(dir, filepath.ToSlash(filepath.Clean(local))+"/")
	if !ok {
		return dir
	}
	if strings.Contains(remote, `\`) && !strings.Contains(remote, "/") {
		return strings.TrimSuffix(remote, `\`) + `\` + strings.ReplaceAll(rest, "/", `\`)
	}
	return strings.TrimSuffix(remote, "/") + "/" + rest
}
