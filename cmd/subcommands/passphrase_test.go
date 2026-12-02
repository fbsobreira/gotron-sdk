package cmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fbsobreira/gotron-sdk/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubTerminal makes stdin look like a terminal (or not) whose password
// reads return inputs in order, and returns how many reads were made.
// Not for parallel tests: these are process-wide globals.
func stubTerminal(t *testing.T, isTerminal bool, inputs ...string) *int {
	t.Helper()
	prevIsTerm, prevRead := stdinIsTerminal, readPassword
	reads := 0
	stdinIsTerminal = func() bool { return isTerminal }
	readPassword = func() ([]byte, error) {
		if reads >= len(inputs) {
			return nil, errors.New("unexpected passphrase prompt")
		}
		reads++
		return []byte(inputs[reads-1]), nil
	}
	t.Cleanup(func() { stdinIsTerminal, readPassword = prevIsTerm, prevRead })
	return &reads
}

// setPassphraseFlags sets --passphrase-file and --passphrase for one test.
func setPassphraseFlags(t *testing.T, file string, prompt bool) {
	t.Helper()
	prevFile, prevPrompt := passphraseFilePath, userProvidesPassphrase
	passphraseFilePath, userProvidesPassphrase = file, prompt
	t.Cleanup(func() { passphraseFilePath, userProvidesPassphrase = prevFile, prevPrompt })
}

func TestGetPassphraseWithConfirm(t *testing.T) {
	dir := t.TempDir()
	pwFile := filepath.Join(dir, "pw")
	require.NoError(t, os.WriteFile(pwFile, []byte("from-file\n"), 0600))
	emptyFile := filepath.Join(dir, "empty")
	require.NoError(t, os.WriteFile(emptyFile, nil, 0600))

	tests := []struct {
		name      string
		file      string
		prompt    bool
		terminal  bool
		inputs    []string
		want      string
		wantErr   string
		wantReads int
		wantWarn  bool
	}{
		{name: "no flags, no terminal: empty default with warning", want: "", wantWarn: true},
		{
			name: "no flags, terminal: prompts", terminal: true,
			inputs: []string{"secret", "secret"}, want: "secret", wantReads: 2,
		},
		{
			name: "no flags, terminal, empty entered: warns", terminal: true,
			inputs: []string{"", ""}, want: "", wantReads: 2, wantWarn: true,
		},
		{
			name: "terminal, mismatched confirmation", terminal: true,
			inputs: []string{"secret", "other"}, wantErr: "does not match", wantReads: 2,
		},
		{
			name: "--passphrase without terminal still prompts", prompt: true,
			inputs: []string{"secret", "secret"}, want: "secret", wantReads: 2,
		},
		{name: "--passphrase-file wins over terminal", file: pwFile, terminal: true, want: "from-file"},
		{name: "empty --passphrase-file warns", file: emptyFile, want: "", wantWarn: true},
		{name: "missing --passphrase-file", file: filepath.Join(dir, "nope"), wantErr: "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setPassphraseFlags(t, tt.file, tt.prompt)
			reads := stubTerminal(t, tt.terminal, tt.inputs...)
			var errW bytes.Buffer

			got, err := getPassphraseWithConfirm(&errW)
			assert.Equal(t, tt.wantReads, *reads, "password reads")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			if tt.wantWarn {
				assert.Contains(t, errW.String(), "empty passphrase")
			} else {
				assert.NotContains(t, errW.String(), "empty passphrase")
			}
			assert.Equal(t, tt.wantReads > 0, strings.Contains(errW.String(), "Enter passphrase:"),
				"prompts are written to errW")
		})
	}
}

// TestKeysAddPQPromptsOnTerminal checks that keys add --scheme without a
// passphrase flag prompts on a terminal and stores the key under what was
// typed, not the empty default.
func TestKeysAddPQPromptsOnTerminal(t *testing.T) {
	pqTestEnv(t, "unused")
	setPassphraseFlags(t, "", false)
	reads := stubTerminal(t, true, "typed", "typed")

	cmd := keysAddCmd()
	require.NoError(t, cmd.Flags().Set("scheme", "ml-dsa-44"))
	_, errOut, err := runKeysCmd(t, cmd, "pq-tty")
	require.NoError(t, err)
	assert.Equal(t, 2, *reads)
	assert.NotContains(t, errOut, "empty passphrase")

	acct, err := store.PQAccountByName("pq-tty")
	require.NoError(t, err)
	_, err = store.DecryptPQKey(acct, "")
	require.Error(t, err, "the empty passphrase must not open the key")
	k, err := store.DecryptPQKey(acct, "typed")
	require.NoError(t, err)
	k.Destroy()
}

// TestKeysAddPQWarnsWithoutTerminal checks that a non-interactive keys add
// --scheme keeps working with the empty default and warns on stderr.
func TestKeysAddPQWarnsWithoutTerminal(t *testing.T) {
	pqTestEnv(t, "unused")
	setPassphraseFlags(t, "", false)
	reads := stubTerminal(t, false)

	cmd := keysAddCmd()
	require.NoError(t, cmd.Flags().Set("scheme", "ml-dsa-44"))
	_, errOut, err := runKeysCmd(t, cmd, "pq-script")
	require.NoError(t, err)
	assert.Zero(t, *reads)
	assert.Contains(t, errOut, "empty passphrase")

	acct, err := store.PQAccountByName("pq-script")
	require.NoError(t, err)
	k, err := store.DecryptPQKey(acct, "")
	require.NoError(t, err)
	k.Destroy()
}

// TestRootDoesNotPromptForOwnPassphraseCommands runs keys add --scheme
// --passphrase through RootCmd: PersistentPreRunE must not prompt first, so
// the command asks exactly twice (passphrase and confirmation), on stderr.
func TestRootDoesNotPromptForOwnPassphraseCommands(t *testing.T) {
	pqTestEnv(t, "unused")
	t.Setenv("TRONCTL_KS_DIR", "")
	t.Setenv("TRONCTL_SIGNER", "") // the pre-run resolves it before the skip
	setPassphraseFlags(t, "", false)
	reads := stubTerminal(t, false, "pw", "pw")

	prevRT, prevConn, prevNode := *rt, conn, node
	prevSigner, prevSignerAddr := signer, signerAddress
	signer = ""
	t.Cleanup(func() {
		if rt.Conn != nil && rt.Conn != prevRT.Conn {
			rt.Conn.Stop()
		}
		*rt, conn, node = prevRT, prevConn, prevNode
		signer, signerAddress = prevSigner, prevSignerAddr
		RootCmd.SetArgs(nil)
		RootCmd.SetOut(nil)
		RootCmd.SetErr(nil)
		// pflag keeps parsed values between Execute calls: reset --scheme so a
		// later `keys add` through RootCmd does not create a PQ key.
		add, _, err := RootCmd.Find([]string{"keys", "add"})
		if assert.NoError(t, err) {
			f := add.Flags().Lookup("scheme")
			assert.NoError(t, f.Value.Set(f.DefValue))
			f.Changed = false
		}
	})
	node = "127.0.0.1:50051" // never dialled: grpc.NewClient is lazy

	var out, errOut bytes.Buffer
	RootCmd.SetOut(&out)
	RootCmd.SetErr(&errOut)
	RootCmd.SetArgs([]string{"keys", "add", "pq-root", "--scheme", "ml-dsa-44", "--passphrase"})
	require.NoError(t, RootCmd.Execute())
	assert.Equal(t, 2, *reads, "one passphrase and one confirmation, no root prompt")
	assert.Contains(t, errOut.String(), "Enter passphrase:")
	assert.NotContains(t, out.String(), "Enter passphrase:")

	acct, err := store.PQAccountByName("pq-root")
	require.NoError(t, err)
	k, err := store.DecryptPQKey(acct, "pw")
	require.NoError(t, err)
	k.Destroy()
}

func TestKeysCommandsReadingOwnPassphrase(t *testing.T) {
	own := map[string]bool{
		"add": true, "recover-from-mnemonic": true, "import-ks": true, "import-private-key": true,
		"import-toolkit": true, "export-private-key": true, "export-ks": true,
	}
	for _, cmd := range keysSub() {
		assert.Equal(t, own[cmd.Name()], readsOwnPassphrase(cmd), "keys %s", cmd.Name())
	}
}
