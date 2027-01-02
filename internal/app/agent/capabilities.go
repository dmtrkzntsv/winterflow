package agent

import (
	"os"
	"runtime"

	"winterflow/internal/domain/command"
	"winterflow/pkg/sysinfo"
	"winterflow/pkg/version"
)

// HostCapabilities collects the host facts every agent reports, regardless of
// topology: platform identity plus hardware specs and the outbound IP.
// diskPath anchors the disk measurement (the agent's data dir mount). Empty
// values are omitted — a capability the host can't provide isn't displayed.
func HostCapabilities(diskPath string) map[string]string {
	caps := map[string]string{
		"os":      runtime.GOOS,
		"arch":    runtime.GOARCH,
		"version": version.GetVersion(),
	}
	if hostname, err := os.Hostname(); err == nil {
		caps["hostname"] = hostname
	}
	for name, value := range map[string]string{
		"server_ip":           sysinfo.ServerIP(),
		"system_cpu_cores":    sysinfo.CPUCores(),
		"system_memory_total": sysinfo.MemoryTotalBytes(),
		"system_disk_total":   sysinfo.DiskTotalBytes(diskPath),
	} {
		if value != "" {
			caps[name] = value
		}
	}
	return caps
}

// Features are the features every agent build reports, the standalone
// binary's embedded agent included; recovery_keys and alerts_sync, which only a
// connected server has, are the runtime's to add. exec means the agent knows the exec
// commands and the x-winterflow commands key, whatever its Docker endpoint:
// on one it cannot use, the commands answer why. exec_env adds variables
// and secrets for a run, exec.run events and exec.history. settings_server
// means the agent knows the backups, monitoring, ports and ingress settings.
// app_base means it answers and checks the base of an edit.
// tunnel means it runs the Cloudflare tunnel connector, on the platforms
// cloudflared has an image for. ingress is whether the proxy runs at registration.
func Features(ingressEnabled bool) map[string]bool {
	return featuresOn(runtime.GOARCH, ingressEnabled)
}

// TunnelSupported reports whether an agent on arch serves tunnel.set and
// sends tunnel.state.
func TunnelSupported(arch string) bool { return arch == "amd64" || arch == "arm64" }

func featuresOn(arch string, ingressEnabled bool) map[string]bool {
	features := map[string]bool{
		"can_install":           true,
		"can_execute":           true,
		"can_fetch_logs":        true,
		"can_monitor":           true,
		"ingress":               ingressEnabled,
		command.FeatureExec:     true,
		command.FeatureSettings: true,
		command.FeatureExecEnv:  true,

		command.FeatureSettingsServer: true,
		command.FeatureAppBase:        true,
	}
	if TunnelSupported(arch) {
		features[command.FeatureTunnel] = true
	}
	return features
}
