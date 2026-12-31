// SPDX-License-Identifier: MIT

package security

import (
	"time"

	"github.com/ankit373/hydra/internal/provider"
)

// Record saves what a later report is compared against: a fingerprint for each
// head that has none, then today's coverage. Build only reads.
func Record(heads []provider.Head) (added int, r *Report, err error) {
	if added, err = RecordHeads(heads); err != nil {
		return 0, nil, err
	}
	if r, err = Build(heads); err != nil {
		return added, nil, err
	}
	return added, r, recordScore(DefaultScoreHistoryPath(), r.Coverage, time.Now())
}
