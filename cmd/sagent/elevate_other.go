//go:build !windows

package main

// Windows 以外 (Linux テスト・ビルド) 向けの昇格・GUI ヘルパースタブ。

func isProcessElevated() bool                      { return true }
func canReadDirOrConfig(_ string) bool             { return true }
func canWriteDir(_ string) bool                    { return true }
func stopRunningAgent()                            {}
func relaunchElevated(_ string, _ ...string) error { return nil }
func launchElevatedHelper(_, _ string) error       { return nil }
func handleElevatedAction(_, _ string) int         { return 0 }
func isAutostartTaskRegistered() bool              { return false }
func ensureAutostartTask(_ string)                 {}
func acquireSingleInstance() bool                  { return true }
func acquireSingleInstanceFor(_ bool) bool         { return true }
func openSettingsDialog(_ uintptr, _, _, _ string) {}
func runInitialPairPrompt(_, _, _ string, _ ...string) bool {
	return false
}
