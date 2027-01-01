// SPDX-License-Identifier: AGPL-3.0-only

package commits

import "time"

func (s *Service) SetLoadLimit(d time.Duration) { s.loadLimit = d }

func (s *Service) SetTemplateInterval(d time.Duration) { s.templateInterval = d }
