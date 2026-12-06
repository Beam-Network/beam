// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package gcc

import (
	"time"
)

type acknowledgment struct {
	SequenceNumber uint16
	Size           int
	Departure      time.Time
	Arrival        time.Time
}
