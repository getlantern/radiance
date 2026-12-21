//go:build with_unredacted_logs

package logsafe

// LocalRedaction is false only in builds with the with_unredacted_logs tag, which leave
// credentials in the log file and in curl commands.
const LocalRedaction = false
