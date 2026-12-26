package kiroacct

import (
	"os"
	"path/filepath"
)

// crewVaultPresent reports whether Kiro Crew keeps its own sign-in (an
// encrypted vault under <dataHome>/kas). When it does not, Crew follows the
// Kiro CLI's sign-in, so switching the CLI switches Crew with it.
func crewVaultPresent(dataHome string) bool {
	if dataHome == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(dataHome, "kas", ".vault", "secrets.enc"))
	return err == nil && fi.Size() > 0
}
