package main

import (
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSudoUserRefusesRootMissingOrInvalid(t *testing.T) {
	for _, uid := range []string{"", "0", "x"} {
		t.Setenv("SUDO_UID", uid)
		t.Setenv("SUDO_GID", "20")
		_, _, _, err := sudoUser()
		assert.Error(t, err, "SUDO_UID=%q", uid)
	}
}

func TestSudoUserIsTheSudoUser(t *testing.T) {
	t.Setenv("SUDO_UID", strconv.Itoa(os.Getuid()))
	t.Setenv("SUDO_GID", strconv.Itoa(os.Getgid()))
	cred, home, name, err := sudoUser()
	require.NoError(t, err)
	assert.Equal(t, uint32(os.Getuid()), cred.Uid)
	assert.Equal(t, uint32(os.Getgid()), cred.Gid)
	assert.NotEmpty(t, cred.Groups)
	assert.NotEmpty(t, home)
	assert.NotEmpty(t, name)
}

func TestSetgroupsListFitsSetgroups(t *testing.T) {
	ids := []string{"bad"}
	for i := range 2 * ngroupsMax {
		ids = append(ids, strconv.Itoa(100+i))
	}
	ids = append(ids, "20")
	groups := setgroupsList(20, ids)
	assert.Len(t, groups, ngroupsMax)
	assert.Equal(t, uint32(20), groups[0], "the primary group must survive the cap")
	assert.Equal(t, uint32(100), groups[1])
}

func TestUserEnvReplacesIdentity(t *testing.T) {
	t.Setenv("HOME", "/var/root")
	t.Setenv("USER", "root")
	t.Setenv("LOGNAME", "root")
	t.Setenv(utunFDEnv, "7")
	t.Setenv("IOSMEM_TEST_KEEP", "1")
	env := userEnv("/Users/u", "u")
	assert.Subset(t, env, []string{"HOME=/Users/u", "USER=u", "LOGNAME=u", "IOSMEM_TEST_KEEP=1"})
	for _, kv := range []string{"HOME=/var/root", "USER=root", "LOGNAME=root", utunFDEnv + "=7"} {
		assert.NotContains(t, env, kv)
	}
}
