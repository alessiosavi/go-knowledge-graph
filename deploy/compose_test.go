package deploy_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func defaultCompose(t *testing.T) composeModel {
	t.Helper()
	return renderCompose(t, writeFixture(t, "MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key"))
}

func wantServices(t *testing.T, model composeModel, want ...string) {
	t.Helper()
	var got []string
	for name, service := range model.Services {
		if len(service.Profiles) > 0 {
			continue
		}
		got = append(got, name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("services = %v, want %v", got, want)
	}
}

func wantDependencies(t *testing.T, gkg composeService, want ...string) {
	t.Helper()
	var got []string
	for name, dep := range gkg.DependsOn {
		got = append(got, name)
		if dep.Condition != "service_healthy" {
			t.Errorf("dependency %s must be healthy", name)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dependencies = %v, want %v", got, want)
	}
}

func TestComposeDefaultStackRunsModelServices(t *testing.T) {
	model := defaultCompose(t)
	wantServices(t, model, "memgraph", "gkg", "sidecar", "docling", "edge-init", "edge")
	for _, name := range []string{"sidecar", "docling"} {
		if len(model.Services[name].Profiles) != 0 {
			t.Errorf("%s still requires a profile", name)
		}
	}
	gkg := model.Services["gkg"]
	wantDependencies(t, gkg, "memgraph", "sidecar", "docling")
	wantEnv(t, gkg, "GKG_EXTRACTOR_MODE", "sidecar")
	wantEnv(t, gkg, "GKG_CONVERTER_MODE", "docling")
	wantEnv(t, gkg, "GKG_EXTRACTOR_SIDECAR_URL", "http://sidecar:8090")
	wantEnv(t, gkg, "GKG_CONVERTER_URL", "http://docling:5001")
	wantEnv(t, gkg, "GKG_INGEST_SPOOL_DIR", "/var/lib/gkg/ingest-spool")
	wantEnv(t, gkg, "GKG_EXTRACTOR_SIDECAR_TIMEOUT_S", "300")
	if _, ok := model.Volumes["gkg-data"]; !ok {
		t.Error("gkg-data volume missing")
	}
	found := false
	for _, v := range gkg.Volumes {
		if v.Type == "volume" && strings.HasSuffix(v.Source, "gkg-data") && v.Target == "/var/lib/gkg" && !v.ReadOnly {
			found = true
		}
	}
	if !found {
		t.Error("writable gkg-data mount missing")
	}
	if _, ok := model.Volumes["gkg-agent-state"]; !ok {
		t.Error("gkg-agent-state volume missing")
	}
	found = false
	for _, v := range gkg.Volumes {
		if v.Type == "volume" && strings.HasSuffix(v.Source, "gkg-agent-state") && v.Target == "/var/lib/gkg/agent-state" && !v.ReadOnly {
			found = true
		}
	}
	if !found {
		t.Error("writable gkg-agent-state mount missing")
	}
}

func TestGKGVolumeOwnership(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy/Dockerfile.gkg"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(data)
	ownership := strings.Index(dockerfile, "mkdir -p /var/lib/gkg/ingest-spool /var/lib/gkg/agent-state && chown -R gkg:gkg /var/lib/gkg")
	if ownership < 0 || ownership > strings.Index(dockerfile, "USER gkg") {
		t.Error("data volume must inherit gkg ownership before switching user")
	}
}

func TestComposeSidecarCustomModelRevision(t *testing.T) {
	revision := strings.Repeat("a", 40)
	model := renderCompose(t, writeFixture(t,
		"MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key",
		"GLINEREL_MODEL=org/custom", "GLINEREL_MODEL_REVISION="+revision))
	sidecar := model.Services["sidecar"]
	if sidecar.Build.Args["GLINEREL_MODEL"] != "org/custom" || sidecar.Build.Args["GLINEREL_MODEL_REVISION"] != revision {
		t.Fatal("sidecar build must receive the custom repository and its immutable revision")
	}
	wantEnv(t, sidecar, "GLINEREL_MODEL", "org/custom")
}

func TestComposeDoclingEntrypoint(t *testing.T) {
	for _, key := range []string{"", "synthetic-test-key"} {
		model := renderCompose(t, writeFixture(t,
			"MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key", "DOCLING_API_KEY="+key))
		docling := model.Services["docling"]
		if len(docling.Entrypoint) != 4 || !slices.Equal(docling.Entrypoint[:2], []string{"/bin/sh", "-c"}) || docling.Entrypoint[3] != "--" {
			t.Fatal("docling must wrap the image command with a shell and an explicit $0")
		}
		// `compose config` re-escapes a literal $ as $$ in its output. A source
		// without $$ would be interpolated at config time (to the host value,
		// normally empty), so these escaped forms only survive when the
		// container shell — not Compose — expands them.
		for _, literal := range []string{`"$${DOCLING_SERVE_API_KEY:-}"`, `"$$@"`} {
			if !strings.Contains(docling.Entrypoint[2], literal) {
				t.Errorf("rendered docling entrypoint must keep %q for the container shell", literal)
			}
		}
		if !slices.Equal(docling.Command, []string{"docling-serve", "run"}) {
			t.Fatal("docling must explicitly restore the image command")
		}
		wantEnv(t, docling, "DOCLING_SERVE_API_KEY", key)
		wantEnv(t, model.Services["gkg"], "GKG_CONVERTER_API_KEY", key)
	}
}

func TestDoclingEntrypointAPIKey(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy/docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Services map[string]struct {
			Entrypoint []string `yaml:"entrypoint"`
			Command    []string `yaml:"command"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	docling := config.Services["docling"]
	if len(docling.Entrypoint) != 4 || docling.Entrypoint[0] != "/bin/sh" || docling.Entrypoint[1] != "-c" {
		t.Fatal("docling must have a shell wrapper with an explicit $0")
	}
	// Compose turns $$ into a literal $ before handing the script to /bin/sh.
	docling.Entrypoint[2] = strings.ReplaceAll(docling.Entrypoint[2], "$$", "$")
	bin := t.TempDir()
	stub := `#!/bin/sh
printf 'present=%s\nkey=%s\n' "${DOCLING_SERVE_API_KEY+x}" "${DOCLING_SERVE_API_KEY-}"
printf 'arg=%s\n' "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "docling-serve"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, key, present string
		set                bool
	}{
		{name: "empty", set: true},
		{name: "unset"},
		{name: "non-empty", key: `synthetic $key # "quoted"`, present: "x", set: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(slices.Clone(docling.Entrypoint[1:]), docling.Command...)
			cmd := exec.Command(docling.Entrypoint[0], args...)
			cmd.Env = []string{"PATH=" + bin}
			if tc.set {
				cmd.Env = append(cmd.Env, "DOCLING_SERVE_API_KEY="+tc.key)
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("docling wrapper: %v\n%s", err, out)
			}
			want := "present=" + tc.present + "\nkey=" + tc.key + "\narg=run\n"
			if string(out) != want {
				t.Fatalf("wrapper output = %q, want %q", out, want)
			}
		})
	}
}

func TestComposeEnvFileFollowsGKGEnvFile(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy/docker-compose.yml"))
	if err != nil {
		t.Fatal("read compose source")
	}
	if !strings.Contains(string(data), "${GKG_ENV_FILE:-../.env}") {
		t.Error("gkg env_file does not follow GKG_ENV_FILE")
	}
	model := renderCompose(t, writeFixture(t, "MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key", "GKG_PROBE_ONLY_IN_FILE=from-fixture"))
	wantEnv(t, model.Services["gkg"], "GKG_PROBE_ONLY_IN_FILE", "from-fixture")
}

func TestComposePortsLoopbackOnly(t *testing.T) {
	for name, service := range defaultCompose(t).Services {
		if len(service.Profiles) > 0 {
			continue
		}
		if len(service.Ports) == 0 && name != "edge-init" {
			t.Errorf("%s has no published port", name)
		}
		for _, port := range service.Ports {
			if port.HostIP != "127.0.0.1" {
				t.Errorf("%s published port is not loopback-only", name)
			}
		}
	}
}

func TestComposePortOverrides(t *testing.T) {
	for _, overrides := range []bool{false, true} {
		lines := []string{"MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key"}
		want := map[string]string{"memgraph": "7687", "gkg": "8080", "sidecar": "8090", "docling": "5001"}
		if overrides {
			lines = append(lines, "MEMGRAPH_PORT=17687", "GKG_PORT=18080", "SIDECAR_PORT=18090", "DOCLING_PORT=15001")
			want = map[string]string{"memgraph": "17687", "gkg": "18080", "sidecar": "18090", "docling": "15001"}
		}
		model := renderCompose(t, writeFixture(t, lines...))
		for name, published := range want {
			ports := model.Services[name].Ports
			targets := map[string]int{"memgraph": 7687, "gkg": 8080, "sidecar": 8090, "docling": 5001}
			if len(ports) != 1 || ports[0].Published != published || ports[0].Target != targets[name] {
				t.Errorf("%s port mapping differs (overrides=%v)", name, overrides)
			}
		}
	}
}

func TestComposeRestartAndLogRotation(t *testing.T) {
	for name, service := range defaultCompose(t).Services {
		if len(service.Profiles) > 0 {
			continue
		}
		if service.Restart != "unless-stopped" && !(name == "edge-init" && service.Restart == "no") {
			t.Errorf("%s restart policy missing", name)
		}
		if service.Logging.Driver != "json-file" || service.Logging.Options["max-size"] != "10m" || service.Logging.Options["max-file"] != "3" {
			t.Errorf("%s log rotation differs", name)
		}
	}
}

func TestComposeLogRotationOverrides(t *testing.T) {
	model := renderCompose(t, writeFixture(t, "MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key",
		"GKG_LOG_MAX_SIZE=50m", "GKG_LOG_MAX_FILE=10"))
	for name, service := range model.Services {
		if service.Logging.Driver != "" && (service.Logging.Options["max-size"] != "50m" || service.Logging.Options["max-file"] != "10") {
			t.Errorf("%s log rotation does not use the overrides", name)
		}
	}
}

func TestComposeJournaldFromMake(t *testing.T) {
	root := repoRoot(t)
	unit, err := os.ReadFile(filepath.Join(root, "deploy/aws/box/gkg-stack.service"))
	if err != nil {
		t.Fatal(err)
	}
	var boot []string
	for _, line := range strings.Split(string(unit), "\n") {
		if command, ok := strings.CutPrefix(line, "ExecStart="); ok {
			boot = strings.Fields(command)
		}
	}
	if !slices.Equal(boot, []string{"/usr/bin/flock", "/run/gkg-ops.lock", "/usr/bin/make", "-C", "/opt/gkg", "up-cached"}) ||
		strings.Contains(string(unit), "EnvironmentFile=") {
		t.Fatalf("unexpected cached boot command: %q", boot)
	}

	const base = "deploy/docker-compose.yml"
	const override = "deploy/compose.journald.yml"
	settings := "MEMGRAPH_PASSWORD=test-only\nGKG_API_KEY=synthetic-test-key\nGKG_LOG_MAX_SIZE=50m\nGKG_LOG_MAX_FILE=10\n"
	baseline := renderCompose(t, writeFixture(t, settings))
	for _, driver := range []string{"unset", "json-file", "journald"} {
		t.Run(driver, func(t *testing.T) {
			box := t.TempDir()
			makefile, err := os.ReadFile(filepath.Join(root, "Makefile"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(box, "Makefile"), makefile, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(root, "deploy"), filepath.Join(box, "deploy")); err != nil {
				t.Fatal(err)
			}
			modeFile := filepath.Join(box, "logging.mode")
			if driver != "unset" {
				if err := os.WriteFile(modeFile, []byte(driver+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			fixture := filepath.Join(box, ".env")
			if err := os.WriteFile(fixture, []byte(settings), 0600); err != nil {
				t.Fatal(err)
			}
			journalConfig := filepath.Join(box, "journal-config")
			if err := os.Mkdir(journalConfig, 0700); err != nil {
				t.Fatal(err)
			}
			if driver == "journald" {
				if err := os.WriteFile(filepath.Join(journalConfig, "50-gkg.conf"), []byte("[Journal]\nStorage=persistent\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Simulate flock on hosts without it and map the unit's checkout to
			// the fixture. Run with only the test paths under env -i.
			flock := filepath.Join(box, "flock")
			if err := os.WriteFile(flock, []byte("#!/bin/sh\n[ \"$1\" = /run/gkg-ops.lock ] || exit 1\nshift\nexec \"$@\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			commands := map[string][]string{
				"up":        {boot[2], "-n", "-C", box, "up"},
				"up-cached": {boot[2], "-n", "-C", box, "up-cached"},
				"unit":      {flock, boot[1], boot[2], "-n", boot[3], box, boot[5]},
			}
			for name, args := range commands {
				t.Run(name, func(t *testing.T) {
					cmd := exec.Command("/usr/bin/env", append([]string{"-i", "PATH=/usr/bin:/bin", "LOGGING_MODE_FILE=" + modeFile, "GKG_JOURNALD_CONF_DIR=" + journalConfig}, args...)...)
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("make dry run: %v\n%s", err, out)
					}
					prefix := `docker compose  --env-file ".env" -f ` + base
					files := []string{base}
					if driver == "journald" {
						prefix += " -f " + override
						files = append(files, override)
					}
					if !strings.Contains(string(out), prefix+" up -d ") {
						t.Fatalf("wrong compose command in %s:\n%s", name, out)
					}
					model := renderCompose(t, fixture, files...)
					for service, want := range baseline.Services {
						got := model.Services[service].Logging
						if driver == "journald" && service == "gkg" {
							want.Logging.Driver = "journald"
							want.Logging.Options = map[string]string{"tag": "gkg"}
						}
						if !reflect.DeepEqual(got, want.Logging) {
							t.Errorf("%s logging = %+v, want %+v", service, got, want.Logging)
						}
					}
				})
			}
		})
	}
}

func TestComposeMemoryBudget(t *testing.T) {
	model := defaultCompose(t)
	if model.Services["edge"].MemLimit != 704<<20 || model.Services["memgraph"].MemLimit != 1344<<20 || !slices.Contains(model.Services["memgraph"].Command, "--memory-limit=832") {
		t.Error("provisional edge budget must keep Memgraph's 512 MiB headroom and the 14 GiB total")
	}
	floors := map[string]int64{"memgraph": 1 << 30, "gkg": 512 << 20, "sidecar": 2 << 30, "docling": 2 << 30, "edge": 128 << 20}
	var total int64
	for name, floor := range floors {
		limit := model.Services[name].MemLimit
		if limit < floor {
			t.Errorf("%s memory limit below floor", name)
		}
		total += limit
	}
	if total > 14<<30 {
		t.Error("memory budget exceeds 14 GiB")
	}
	var internal int64
	for _, arg := range model.Services["memgraph"].Command {
		if value, ok := strings.CutPrefix(arg, "--memory-limit="); ok {
			internal, _ = strconv.ParseInt(value, 10, 64)
		}
	}
	if internal <= 0 || internal >= model.Services["memgraph"].MemLimit>>20 {
		t.Error("memgraph internal memory limit must be positive and below its container limit")
	}
}

func TestComposeMemgraphMemoryOverrides(t *testing.T) {
	model := renderCompose(t, writeFixture(t, "MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key",
		"MEMGRAPH_MEMORY_LIMIT_MIB=1408", "MEMGRAPH_MEM_LIMIT=1920m"))
	memgraph := model.Services["memgraph"]
	if memgraph.MemLimit != 1920<<20 || !slices.Contains(memgraph.Command, "--memory-limit=1408") {
		t.Errorf("memgraph limits do not use the overrides: mem_limit=%d command=%v", memgraph.MemLimit, memgraph.Command)
	}
}

func TestComposeGOMEMLIMITOverridable(t *testing.T) {
	for _, tc := range []struct {
		extra []string
		want  string
	}{
		{nil, "640MiB"},
		{[]string{"GOMEMLIMIT=512MiB"}, "512MiB"},
	} {
		lines := append([]string{"MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key"}, tc.extra...)
		wantEnv(t, renderCompose(t, writeFixture(t, lines...)).Services["gkg"], "GOMEMLIMIT", tc.want)
	}
}

func TestComposeImagesPinned(t *testing.T) {
	model := defaultCompose(t)
	for _, name := range []string{"memgraph", "docling", "edge-init", "edge"} {
		if !strings.Contains(model.Services[name].Image, "@sha256:") {
			t.Errorf("%s image is not digest-pinned", name)
		}
	}
}

func TestComposeLightOverride(t *testing.T) {
	for _, mode := range []string{"mock", "openai"} {
		lines := []string{"MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key"}
		if mode == "openai" {
			lines = append(lines, "GKG_LIGHT_EXTRACTOR_MODE=openai")
		}
		model := renderCompose(t, writeFixture(t, lines...), "deploy/docker-compose.yml", "deploy/compose.light.yml")
		wantServices(t, model, "memgraph", "gkg", "edge-init", "edge")
		wantDependencies(t, model.Services["gkg"], "memgraph")
		wantEnv(t, model.Services["gkg"], "GKG_EXTRACTOR_MODE", mode)
		wantEnv(t, model.Services["gkg"], "GKG_CONVERTER_MODE", "off")
	}
}

func TestComposeEdgeWiring(t *testing.T) {
	model := defaultCompose(t)
	edge, init := model.Services["edge"], model.Services["edge-init"]
	if edge.DependsOn["gkg"].Condition != "service_healthy" || edge.DependsOn["edge-init"].Condition != "service_completed_successfully" {
		t.Error("edge needs healthy gkg and completed edge-init")
	}
	for key, value := range map[string]string{
		"MODSEC_RESP_BODY_ACCESS": "Off", "ALLOWED_METHODS": "GET HEAD POST PUT OPTIONS DELETE",
		"MODSEC_REQ_BODY_LIMIT": "22020096", "MODSEC_REQ_BODY_NOFILES_LIMIT": "4259840",
		"MODSEC_REQ_BODY_LIMIT_ACTION": "Reject", "NGINX_WORKER_PROCESSES": "2",
		"MODSEC_AUDIT_LOG_PARTS": "ADEFHZ", "PARANOIA": "1", "BLOCKING_PARANOIA": "1", "ANOMALY_INBOUND": "5",
		"GKG_API_KEY":         "synthetic-test-key",
		"GKG_AGENT_TIMEOUT_S": "60", "EDGE_ASK_TIMEOUT_S": "",
	} {
		wantEnv(t, edge, key, value)
	}
	if init.User != "0:0" || init.MemLimit != 64<<20 {
		t.Error("edge-init must be a bounded root one-shot")
	}
	mounts := map[string]bool{}
	for _, v := range edge.Volumes {
		mounts[v.Target] = v.ReadOnly
	}
	for _, target := range []string{
		"/etc/nginx/templates/conf.d/default.conf.template", "/etc/nginx/edge-certs", "/etc/nginx/edge-auth", "/var/www/acme",
		"/etc/nginx/templates/modsecurity.d/setup.conf.template",
		"/docker-entrypoint.d/15-validate-env.envsh",
		"/etc/modsecurity.d/owasp-crs/rules/REQUEST-900-EXCLUSION-RULES-BEFORE-CRS.conf",
		"/etc/modsecurity.d/owasp-crs/rules/RESPONSE-999-EXCLUSION-RULES-AFTER-CRS.conf",
	} {
		if !mounts[target] {
			t.Errorf("read-only mount missing: %s", target)
		}
	}
	found := false
	for _, v := range init.Volumes {
		if v.Type == "bind" && strings.HasSuffix(v.Source, "/htpasswd") {
			found = v.ReadOnly && !v.Bind.CreateHostPath
		}
	}
	if !found {
		t.Error("htpasswd bind must be read-only and refuse auto-creation")
	}
	for _, name := range []string{"edge-certs", "edge-auth", "acme-webroot", "letsencrypt"} {
		if _, ok := model.Volumes[name]; !ok {
			t.Errorf("volume missing: %s", name)
		}
	}
}

func TestComposeAgentStatePrecedence(t *testing.T) {
	serviceFile := writeFixture(t, "GKG_AGENT_STATE=memory")
	for _, tc := range []struct {
		name, fileMode, shellMode, want string
	}{
		{name: "default overrides service file", want: "off"},
		{name: "interpolation file enables both", fileMode: "memory", want: "memory"},
		{name: "shell overrides interpolation file", fileMode: "memory", shellMode: "off", want: "off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := []string{"MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key"}
			if tc.fileMode != "" {
				lines = append(lines, "GKG_AGENT_STATE="+tc.fileMode)
			}
			var shell []string
			if tc.shellMode != "" {
				shell = []string{"GKG_AGENT_STATE=" + tc.shellMode}
			}
			model := renderComposeWithServiceEnv(t, writeFixture(t, lines...), serviceFile, shell)
			for _, name := range []string{"gkg", "edge"} {
				got := model.Services[name].Environment["GKG_AGENT_STATE"]
				if got == nil || *got != tc.want {
					t.Errorf("%s must use GKG_AGENT_STATE=%s", name, tc.want)
				}
			}
		})
	}
}

func TestComposeEdgeCheckUsesProductionLimits(t *testing.T) {
	fixture := writeFixture(t, "MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key")
	model := renderCompose(t, fixture, "deploy/docker-compose.yml", "deploy/compose.light.yml", "deploy/compose.edgecheck.yml")
	edge := model.Services["edge"]
	if edge.MemLimit != 704<<20 {
		t.Fatal("edge acceptance must use the production memory limit")
	}
	for key, value := range map[string]string{
		"MODSEC_REQ_BODY_LIMIT": "22020096", "MODSEC_REQ_BODY_NOFILES_LIMIT": "4259840",
		"MODSEC_REQ_BODY_LIMIT_ACTION": "Reject", "NGINX_WORKER_PROCESSES": "2",
	} {
		wantEnv(t, edge, key, value)
	}
}

func TestComposeEdgeBind(t *testing.T) {
	for _, bind := range []string{"127.0.0.1", "0.0.0.0"} {
		model := renderCompose(t, writeFixture(t, "MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key", "EDGE_BIND="+bind, "EDGE_HTTP_PORT=28080", "EDGE_HTTPS_PORT=28443"))
		ports := model.Services["edge"].Ports
		if len(ports) != 2 {
			t.Fatal("edge must publish exactly HTTP and HTTPS")
		}
		for _, port := range ports {
			if port.HostIP != bind || (port.Target != 8080 && port.Target != 8443) || (port.Target == 8080 && port.Published != "28080") || (port.Target == 8443 && port.Published != "28443") {
				t.Error("edge port mapping differs")
			}
		}
	}
}

func TestComposeEdgeRequiresKey(t *testing.T) {
	fixture := writeFixture(t, "MEMGRAPH_PASSWORD=test-only")
	cmd := exec.Command("docker", "compose", "--env-file", fixture, "-f", "deploy/docker-compose.yml", "config", "-q")
	cmd.Dir, cmd.Env = repoRoot(t), append(minimalEnv(), "GKG_ENV_FILE="+fixture, "EDGE_WAF_ENV="+filepath.Join(t.TempDir(), "absent.env"))
	version := exec.Command("docker", "compose", "version")
	version.Env = cmd.Env
	if version.Run() != nil {
		t.Skip("docker compose unavailable")
	}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "GKG_API_KEY") {
		t.Error("missing GKG_API_KEY must fail by variable name")
	}
}

func TestComposeCertProfile(t *testing.T) {
	model := defaultCompose(t)
	cert, ok := model.Services["certbot"]
	// config includes profiled services; they are not started by default.
	if !ok || !slices.Equal(cert.Profiles, []string{"cert"}) || !strings.Contains(cert.Image, "@sha256:") || cert.MemLimit != 256<<20 {
		t.Fatal("certbot must be pinned, bounded, and profile-only")
	}
}

func TestComposeCertInstaller(t *testing.T) {
	cert := defaultCompose(t).Services["certbot"]
	mounts := map[string]bool{}
	for _, v := range cert.Volumes {
		mounts[v.Target] = v.ReadOnly
	}
	for _, target := range []string{"/etc/letsencrypt", "/var/www/acme", "/etc/nginx/edge-certs"} {
		ro, ok := mounts[target]
		if !ok || ro {
			t.Errorf("certbot needs writable %s", target)
		}
	}
	if !mounts["/edge-install-cert.sh"] {
		t.Error("certbot installer must be mounted read-only")
	}
}

func TestDoclingEntrypointSyncWait(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy/docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Services map[string]struct {
			Entrypoint  []string          `yaml:"entrypoint"`
			Command     []string          `yaml:"command"`
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	docling := config.Services["docling"]
	if got := docling.Environment["GKG_CONVERTER_TIMEOUT_S"]; got != "${GKG_CONVERTER_TIMEOUT_S:-300}" {
		t.Errorf("docling GKG_CONVERTER_TIMEOUT_S = %q, want the shared HTTP timeout", got)
	}
	if got := docling.Environment["DOCLING_SERVE_MAX_SYNC_WAIT"]; got == "" || got != config.Services["gkg"].Environment["GKG_CONVERTER_SYNC_WAIT_S"] {
		t.Errorf("docling DOCLING_SERVE_MAX_SYNC_WAIT = %q, want the same expression as GKG_CONVERTER_SYNC_WAIT_S", got)
	}
	script := strings.ReplaceAll(docling.Entrypoint[2], "$$", "$")
	bin := t.TempDir()
	stub := "#!/bin/sh\nprintf '%s' \"${DOCLING_SERVE_MAX_SYNC_WAIT-unset}\"\n"
	if err := os.WriteFile(filepath.Join(bin, "docling-serve"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, budget, wait, want string }{
		{name: "default budget", want: "280"},
		{name: "long budget", budget: "1800", want: "1780"},
		{name: "explicit wait kept", budget: "1800", wait: "500", want: "500"},
		{name: "leading zeros are decimal", budget: "0600", want: "580"},
		{name: "non-numeric budget", budget: "30m", want: "280"},
		{name: "zero budget uses default", budget: "000", want: "280"},
		{name: "zero wait uses default", budget: "1800", wait: "0", want: "1780"},
		{name: "tiny budget floors", budget: "15", want: "10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("/bin/sh", "-c", script, "--", "docling-serve", "run")
			cmd.Env = []string{"PATH=" + bin, "DOCLING_SERVE_MAX_SYNC_WAIT=" + tc.wait}
			if tc.budget != "" {
				cmd.Env = append(cmd.Env, "GKG_CONVERTER_TIMEOUT_S="+tc.budget)
			}
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != tc.want {
				t.Fatalf("sync wait = %q (err %v), want %s", out, err, tc.want)
			}
		})
	}
}

func TestComposeConverterBudgets(t *testing.T) {
	for _, tc := range []struct {
		name, syncWait, doclingWait, want string
	}{
		{name: "derive"},
		{name: "shared override", syncWait: "1500", want: "1500"},
		{name: "docling override", syncWait: "1500", doclingWait: "1700", want: "1700"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := renderCompose(t, writeFixture(t, "MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key",
				"GKG_CONVERTER_TIMEOUT_S=1800", "GKG_CONVERTER_DOCUMENT_TIMEOUT_S=1200",
				"GKG_CONVERTER_SYNC_WAIT_S="+tc.syncWait, "DOCLING_MAX_SYNC_WAIT="+tc.doclingWait))
			wantEnv(t, model.Services["docling"], "DOCLING_SERVE_MAX_SYNC_WAIT", tc.want)
			wantEnv(t, model.Services["gkg"], "GKG_CONVERTER_SYNC_WAIT_S", tc.want)
			wantEnv(t, model.Services["gkg"], "GKG_CONVERTER_DOCUMENT_TIMEOUT_S", "1200")
		})
	}
}

func TestComposeConverterBudgetsWithSeparateEnvFiles(t *testing.T) {
	serviceFile := writeFixture(t, "GKG_CONVERTER_DOCUMENT_TIMEOUT_S=60", "GKG_CONVERTER_SYNC_WAIT_S=200")
	t.Run("document budget from service file", func(t *testing.T) {
		interpolationFile := writeFixture(t, "MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key")
		model := renderComposeWithServiceEnv(t, interpolationFile, serviceFile, nil)
		wantEnv(t, model.Services["gkg"], "GKG_CONVERTER_DOCUMENT_TIMEOUT_S", "60")
	})
	t.Run("sync wait supplied to interpolation", func(t *testing.T) {
		interpolationFile := writeFixture(t, "MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key", "GKG_CONVERTER_SYNC_WAIT_S=180")
		model := renderComposeWithServiceEnv(t, interpolationFile, serviceFile, nil)
		wantEnv(t, model.Services["gkg"], "GKG_CONVERTER_DOCUMENT_TIMEOUT_S", "60")
		wantEnv(t, model.Services["gkg"], "GKG_CONVERTER_SYNC_WAIT_S", "180")
		wantEnv(t, model.Services["docling"], "DOCLING_SERVE_MAX_SYNC_WAIT", "180")
	})
}

// The edge renders its bind-mounted config only at container start, and
// compose does not compare mounted file contents. The Makefile's digest of
// exactly those files labels the service, so a changed file recreates it.
func TestComposeEdgeConfigDigest(t *testing.T) {
	model := renderCompose(t, writeFixture(t, "MEMGRAPH_PASSWORD=test-only", "GKG_API_KEY=synthetic-test-key", "EDGE_CONFIG_DIGEST=fixture-digest"))
	edge := model.Services["edge"]
	if got := edge.Labels["gkg.edge-config"]; got != "fixture-digest" {
		t.Fatalf("edge label gkg.edge-config=%q, want the Makefile digest", got)
	}
	root := repoRoot(t)
	var mounted []string
	for _, v := range edge.Volumes {
		if v.Type != "bind" {
			continue
		}
		rel, err := filepath.Rel(root, v.Source)
		if err != nil || strings.HasPrefix(rel, "..") {
			t.Fatalf("edge bind source outside the repository: %s", v.Source)
		}
		mounted = append(mounted, rel)
	}
	listed := strings.Fields(makeVariable(t, "EDGE_CONFIG_FILES"))
	slices.Sort(mounted)
	slices.Sort(listed)
	if !slices.Equal(mounted, listed) {
		t.Fatalf("EDGE_CONFIG_FILES=%v, want every edge bind mount %v", listed, mounted)
	}
	for _, file := range listed {
		if _, err := os.Stat(filepath.Join(root, file)); err != nil {
			t.Errorf("listed edge config file missing: %s", file)
		}
	}
}

func TestComposeBoxData(t *testing.T) {
	model := defaultCompose(t)
	found := false
	for _, mount := range model.Services["gkg"].Volumes {
		if mount.Target == "/etc/gkg/data" {
			found = mount.Type == "bind" && mount.Source == filepath.Join(repoRoot(t), "deploy/box-data") && mount.ReadOnly
		}
	}
	if !found {
		t.Fatal("gkg requires a read-only box-data bind mount")
	}
}

// Dated copies of an env file (box.secrets.env.bak-20260101) hold live secrets:
// the *.env patterns miss them, and Dockerfile.gkg copies the whole context.
func TestEnvBackupsIgnored(t *testing.T) {
	for file, patterns := range map[string][]string{
		".dockerignore": {"**/*.env.*"},
		".gitignore":    {"*.env.*", "!*.env.example"},
	} {
		data, err := os.ReadFile(filepath.Join(repoRoot(t), file))
		if err != nil {
			t.Fatal(err)
		}
		for _, pattern := range patterns {
			if !strings.Contains("\n"+string(data), "\n"+pattern+"\n") {
				t.Errorf("%s omits %s", file, pattern)
			}
		}
	}
}

func TestBoxDataIgnored(t *testing.T) {
	for file, patterns := range map[string][]string{
		".dockerignore": {"deploy/box-data", "deploy/aws/box.domain-seed.json", "deploy/aws/box.stoplist.txt"},
		".gitignore":    {"deploy/box-data/*", "!deploy/box-data/.gitignore", "deploy/aws/box.domain-seed.json", "deploy/aws/box.stoplist.txt"},
	} {
		data, err := os.ReadFile(filepath.Join(repoRoot(t), file))
		if err != nil {
			t.Fatal(err)
		}
		for _, pattern := range patterns {
			if !strings.Contains("\n"+string(data), "\n"+pattern+"\n") {
				t.Errorf("%s omits %s", file, pattern)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(repoRoot(t), "deploy/box-data/.gitignore")); err != nil {
		t.Fatal("box-data needs a tracked placeholder")
	}
}
