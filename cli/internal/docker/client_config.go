package docker

import (
	"fmt"
	"os"

	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// NewClientConfig builds a service.Config by reading world.toml from projectDir.
// projectDir must be an absolute path to the World Engine project root.
func NewClientConfig(projectDir string, debug bool) (*service.Config, error) {
	worldToml, err := worldtoml.LoadDir(projectDir)
	if err != nil {
		userMsg := fmt.Sprintf("Cannot find %s in %s", worldtoml.FileName, projectDir)
		if !eris.Is(err, os.ErrNotExist) {
			userMsg = fmt.Sprintf("Failed to read %s", worldtoml.FileName)
		}

		return nil, eris.Wrap(
			err,
			userMsg+": ensure projectDir points to a valid World Engine project directory",
		)
	}

	return &service.Config{
		RootDir:         projectDir,
		NATSURL:         service.NatsURL(worldToml.Project),
		Debug:           debug,
		WorldToml:       worldToml,
		ManagementToken: service.NewManagementToken(),
	}, nil
}
