package version

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// updateFakes fakes the update commands, records every install target and
// defaults to a successful install.
type updateFakes struct {
	latest string
	resErr error
	insErr error

	installs []string
}

func (f *updateFakes) cmds() updateCmds {
	return updateCmds{
		resolve: func(context.Context) (string, error) { return f.latest, f.resErr },
		install: func(_ context.Context, v string) error {
			f.installs = append(f.installs, v)
			return f.insErr
		},
	}
}

func TestSelfUpdate(t *testing.T) {
	t.Parallel()

	t.Run("newer_version_installs", func(t *testing.T) {
		f := updateFakes{latest: "v3.4.5"}
		res := selfUpdateWith(t.Context(), "v1.0.2", f.cmds())
		require.NoError(t, res.Err)
		assert.True(t, res.Installed)
		assert.Equal(t, "v3.4.5", res.Latest)
		assert.Equal(t, []string{"v3.4.5"}, f.installs)
	})

	t.Run("already_up_to_date", func(t *testing.T) {
		f := updateFakes{latest: "v1.2.3"}
		res := selfUpdateWith(t.Context(), "v1.2.3", f.cmds())
		require.NoError(t, res.Err)
		assert.False(t, res.Installed)
		assert.Empty(t, f.installs)
	})

	t.Run("older_local_never_installs", func(t *testing.T) {
		f := updateFakes{latest: "v1.2.3"}
		res := selfUpdateWith(t.Context(), "v9.0.0", f.cmds())
		require.NoError(t, res.Err)
		assert.False(t, res.Installed)
		assert.Empty(t, f.installs)
		assert.Equal(t, "v1.2.3", res.Latest)
		assert.Equal(t, "update skipped: local build v9.0.0 is newer than the latest published v1.2.3", res.Notice())
	})

	t.Run("dev_build_installs_latest", func(t *testing.T) {
		f := updateFakes{latest: "v1.2.3"}
		res := selfUpdateWith(t.Context(), "dev", f.cmds())
		require.NoError(t, res.Err)
		assert.True(t, res.Installed)
		assert.Equal(t, []string{"v1.2.3"}, f.installs)
	})

	t.Run("pre_release_local_installs", func(t *testing.T) {
		f := updateFakes{latest: "v1.2.3"}
		res := selfUpdateWith(t.Context(), "v1.2.3-rc1", f.cmds())
		require.NoError(t, res.Err)
		assert.True(t, res.Installed)
		assert.Equal(t, []string{"v1.2.3"}, f.installs)
	})

	t.Run("resolve_error_reported", func(t *testing.T) {
		f := updateFakes{resErr: errors.New("offline")}
		res := selfUpdateWith(t.Context(), "v1.0.2", f.cmds())
		require.Error(t, res.Err)
		assert.False(t, res.Installed)
		assert.Empty(t, f.installs)
	})

	t.Run("install_error_reported", func(t *testing.T) {
		f := updateFakes{latest: "v2.5.6", insErr: errors.New("go install: boom")}
		res := selfUpdateWith(t.Context(), "v1.0.3", f.cmds())
		require.Error(t, res.Err)
		assert.Contains(t, res.Err.Error(), "go install: boom")
		assert.False(t, res.Installed)
		assert.Equal(t, "v2.5.6", res.Latest) // the resolve still succeeded
		assert.Equal(t, []string{"v2.5.6"}, f.installs)
	})

	t.Run("unexpected_latest_is_an_error", func(t *testing.T) {
		f := updateFakes{latest: "v2.5.6-rc1"}
		res := selfUpdateWith(t.Context(), "v1.0.3", f.cmds())
		require.Error(t, res.Err)
		assert.Contains(t, res.Err.Error(), `unexpected version "v2.5.6-rc1"`)
		assert.False(t, res.Installed)
		assert.Empty(t, f.installs)
	})

	t.Run("installs_the_resolved_release", func(t *testing.T) {
		// a release published between resolution and installation must not change
		// what gets built: the install target stays pinned to the first resolve
		var resolveCalls int
		var installed []string
		cmds := updateCmds{
			resolve: func(context.Context) (string, error) {
				resolveCalls++
				if resolveCalls == 1 {
					return "v1.0.5", nil
				}
				return "v2.0.0", nil // published right after the first resolve
			},
			install: func(_ context.Context, v string) error {
				installed = append(installed, v)
				return nil
			},
		}
		res := selfUpdateWith(t.Context(), "v1.0.4", cmds)
		require.NoError(t, res.Err)
		assert.True(t, res.Installed)
		assert.Equal(t, 1, resolveCalls) // installation never re-resolves
		assert.Equal(t, []string{"v1.0.5"}, installed)
		assert.Equal(t, installed[0], res.Latest) // the reported version is what was built
	})
}

func TestDecideUpdate(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		current string
		latest  string
		want    updateDecision
	}{
		{"newer_remote", "v1.0.2", "v1.3.0", installUpdate},
		{"dev_build", "dev", "v1.3.0", installUpdate},
		{"empty_build", "", "v1.3.0", installUpdate},
		{"equal_versions", "v1.2.3", "v1.2.3", alreadyCurrent},
		{"older_patch_local", "v1.2.4", "v1.2.3", newerLocal},
		{"older_minor_local", "v2.0.0", "v1.9.9", newerLocal},
		{"pre_release_local", "v1.2.3-rc1", "v1.2.3", installUpdate},
		{"dirty_local", "v1.2.3-dirty", "v1.3.0", installUpdate},
		{"pre_release_local_ahead", "v1.2.4-rc1", "v1.2.3", newerLocal},
		{"dirty_local_same", "v1.2.3-dirty", "v1.2.3", installUpdate},
		{"pre_release_remote", "v1.2.3", "v1.2.3-rc1", uncomparable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, decideUpdate(tc.current, tc.latest))
		})
	}
}

func TestUpdateResultNotice(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		res  UpdateResult
		want string
	}{
		{
			"updated_from_to",
			UpdateResult{Current: "v1.0.4", Latest: "v2.3.7", Installed: true},
			"updated ajent from v1.0.4 to v2.3.7",
		},
		{
			"updated_from_dev",
			UpdateResult{Current: "dev", Latest: "v2.3.7", Installed: true},
			"updated ajent from v0.0.0-dev to v2.3.7",
		},
		{
			"already_up_to_date",
			UpdateResult{Current: "v1.2.3", Latest: "v1.2.3"},
			"ajent is already up to date (v1.2.3)",
		},
		{
			"newer_local_skipped",
			UpdateResult{Current: "v2.0.0", Latest: "v0.1.5"},
			"update skipped: local build v2.0.0 is newer than the latest published v0.1.5",
		},
		{
			"uncomparable_local_skipped",
			UpdateResult{Current: "abc1234", Latest: "v0.1.5"},
			"update skipped: cannot compare local build abc1234 with the latest published v0.1.5",
		},
		{
			"error_printed",
			UpdateResult{Err: errors.New("go install: boom")},
			"update failed: go install: boom",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.res.Notice())
		})
	}
}

func TestVersionLabel(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		version string
		want    string
	}{
		{"empty_reads_dev", "", "v0.0.0-dev"},
		{"dev_reads_dev", "dev", "v0.0.0-dev"},
		{"tag_kept", "v1.2.3", "v1.2.3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, versionLabel(tc.version))
		})
	}
}
