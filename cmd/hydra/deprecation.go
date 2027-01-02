// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

// deprecationsSilenced is the one reading of HYDRA_NO_DEPRECATION_WARNINGS.
func deprecationsSilenced() bool {
	return os.Getenv("HYDRA_NO_DEPRECATION_WARNINGS") == "1"
}

// warnDeprecated says on stderr that v2.0.0 removes cmd, so --json on stdout stays as it was.
func warnDeprecated(cmd *cobra.Command, why string) {
	if deprecationsSilenced() {
		return
	}
	fmt.Fprintf(stderr, "%s: deprecated: %s. v2.0.0 removes this command. "+
		"HYDRA_NO_DEPRECATION_WARNINGS=1 silences this.\n", cmd.CommandPath(), why)
}
