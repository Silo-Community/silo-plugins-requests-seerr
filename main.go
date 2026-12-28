// Command silo-plugins-requests-seerr runs Silo requests with Seerr.
package main

import (
	_ "embed"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/requests"
)

var version string

//go:embed manifest.json
var manifestJSON []byte

func main() {
	system := requests.New(func() requests.Host {
		if h := runtime.Host(); h != nil {
			return h.RequestSystem()
		}
		return nil
	})
	runtime.ServeManifestWithOptions(manifestJSON, version, runtime.CapabilityServers{},
		runtime.WithRequestSystem(system), runtime.WithRequestRules(system), runtime.WithRequestImport(system),
		runtime.WithConfigure(system.Configure), runtime.WithConfigurationChecks(requests.Checks{}))
}
