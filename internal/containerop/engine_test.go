package containerop

import "testing"

// TestParseDockerCLIVersion 从 `docker --version` 提取版本号。
func TestParseDockerCLIVersion(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Docker version 27.1.1, build 6312585", "27.1.1"},
		{"Docker version 20.10.24+dfsg1, build 297e128", "20.10.24+dfsg1"},
		{"something odd", "something odd"},
	}
	for _, tc := range cases {
		if got := parseDockerCLIVersion(tc.in); got != tc.want {
			t.Fatalf("parseDockerCLIVersion(%q)=%q，期望 %q", tc.in, got, tc.want)
		}
	}
}

// TestParseDockerVersion 解析 docker version JSON 的 Client/Server 版本与 API 版本。
func TestParseDockerVersion(t *testing.T) {
	raw := `{"Client":{"Version":"27.1.1","APIVersion":"1.46"},"Server":{"Version":"27.0.3","APIVersion":"1.46"}}`
	client, server, api := parseDockerVersion(raw)
	if client != "27.1.1" || server != "27.0.3" || api != "1.46" {
		t.Fatalf("版本解析=(%q,%q,%q)", client, server, api)
	}
	if client, server, api := parseDockerVersion("not-json"); client != "" || server != "" || api != "" {
		t.Fatalf("非法 JSON 应返回空：(%q,%q,%q)", client, server, api)
	}
}

// TestParseDockerInfo 解析 docker info 的运行期字段。
func TestParseDockerInfo(t *testing.T) {
	raw := `{"ServerVersion":"27.0.3","Driver":"overlay2","CgroupVersion":"2","Architecture":"x86_64",` +
		`"OSType":"linux","Rootless":true,"Containers":5,"Images":12}`
	info := parseDockerInfo(raw)
	if info.Driver != "overlay2" || info.CgroupVersion != "2" || !info.Rootless ||
		info.Architecture != "x86_64" || info.OSType != "linux" || info.Containers != 5 || info.Images != 12 {
		t.Fatalf("docker info 解析不合格: %+v", info)
	}
}

// TestParseAptPolicy 解析 apt-cache policy 的块状输出并取已安装包。
func TestParseAptPolicy(t *testing.T) {
	out := `docker-ce:
  Installed: 5:27.0.3-1~ubuntu.24.04~noble
  Candidate: 5:27.1.1-1~ubuntu.24.04~noble
docker.io:
  Installed: (none)
  Candidate: 24.0.7-0ubuntu4
`
	entries := parseAptPolicy(out)
	if len(entries) != 2 {
		t.Fatalf("条目数=%d，期望 2：%+v", len(entries), entries)
	}
	if entries[0].Package != "docker-ce" || entries[0].Installed != "5:27.0.3-1~ubuntu.24.04~noble" ||
		entries[0].Candidate != "5:27.1.1-1~ubuntu.24.04~noble" {
		t.Fatalf("docker-ce 解析不合格: %+v", entries[0])
	}
	if entries[1].Installed != "(none)" {
		t.Fatalf("docker.io Installed=%q", entries[1].Installed)
	}
}

// TestEngineUnitAllowed 引擎单元白名单只覆盖容器引擎，不放行任意服务。
func TestEngineUnitAllowed(t *testing.T) {
	for _, unit := range []string{"docker", "docker.service", "containerd", "containerd.service"} {
		if !EngineUnitAllowed[unit] {
			t.Fatalf("%q 应在白名单内", unit)
		}
	}
	for _, unit := range []string{"ssh", "sshd", "kore.service", "cron"} {
		if EngineUnitAllowed[unit] {
			t.Fatalf("%q 不应在引擎单元白名单内", unit)
		}
	}
}
