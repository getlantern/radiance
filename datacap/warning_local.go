//go:build !(android || ios || (darwin && !standalone))

package datacap

// sharedWarnings is set where a second backend, in the app's process, can
// acknowledge warnings while this one runs.
var sharedWarnings = false
