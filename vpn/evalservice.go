package vpn

// evalStateFileName names the outbound-eval service's state file in the data
// directory. Renaming it orphans the recorded tokens, so a finished token is
// handed new work and an unfinished assignment is measured again.
const evalStateFileName = "outbound-eval-state"
