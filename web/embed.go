package web

import _ "embed"

// SimulatorHTML holds the embedded single-file Ticket War Simulator UI.
//
//go:embed simulator/index.html
var SimulatorHTML []byte
