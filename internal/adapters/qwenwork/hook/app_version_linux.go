package hook

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

func installedAppVersion() string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, "/usr/bin/dpkg-query", "-W", "-f=${db:Status-Status}\t${Version}\n", "qwen-work-cn").Output()
	if err != nil {
		return ""
	}
	return debAppVersion(string(data))
}

func debAppVersion(output string) string {
	fields := strings.Fields(output)
	if len(fields) == 2 && fields[0] == "installed" {
		return fields[1]
	}
	return ""
}
