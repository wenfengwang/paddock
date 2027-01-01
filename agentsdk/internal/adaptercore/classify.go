// SPDX-License-Identifier: Apache-2.0

package adaptercore

import "go.paddockai.dev/agentsdk/types"

func StatusType(status *int) types.ErrorType {
	if status == nil {
		return types.ErrorHarnessFailed
	}
	switch s := *status; {
	case s == 401 || s == 403:
		return types.ErrorAuthFailed
	case s == 429:
		return types.ErrorRateLimited
	case s == 413:
		return types.ErrorContextTooLong
	case s == 408 || s >= 500 && s <= 599:
		return types.ErrorModelUnavailable
	}
	return types.ErrorHarnessFailed
}
