package cli

import (
	"fmt"
	"runtime/debug"

	cmddoctor "github.com/zigai/sesh/internal/cli/cmd/doctor"
)

const shortCommitLen = 7

func buildIdentity() (string, string) {
	v, c, modified := version, commit, dirty

	if info, ok := debug.ReadBuildInfo(); ok {
		if v == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
			v = info.Main.Version
		}

		for _, setting := range info.Settings {
			switch {
			case setting.Key == "vcs.revision" && c == "none":
				c = setting.Value[:min(shortCommitLen, len(setting.Value))]
			case setting.Key == "vcs.modified" && modified == "":
				modified = setting.Value
			}
		}
	}

	if modified == "true" {
		c += ", dirty"
	}

	return v, c
}

func doctorBuild() cmddoctor.Build {
	v, c := buildIdentity()

	return cmddoctor.Build{Version: v, Commit: c, Date: date}
}

func versionText() string {
	v, c := buildIdentity()

	return fmt.Sprintf("sesh %s (%s)", v, c)
}
