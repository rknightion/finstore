package testpg

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// privateServers names every test that starts a server of its own, by package directory and test
// function, with the reason. Start refuses any other test.
var privateServers = map[string]string{
	"app/TestBootstrapAndHealthcheckExportNothing":                     "runs bootstrap with its own passwords on a server that has no roles",
	"app/TestBootstrapReportsMCPSettingsTheRoleChangedForItself":       "changes the settings of finstore_mcp",
	"app/TestBootstrapTurnsTheMCPLoginOnAndOffWithItsPassword":         "turns the finstore_mcp login on and off",
	"app/TestServiceEndToEnd":                                          "sets a service up from an empty server, as an operator does",
	"store/TestBootstrapAndMigrateAreIdempotent":                       "creates the roles, and compares them after a second run",
	"store/TestBootstrapReportsWhatTheMCPRoleChangedForItself":         "changes the settings of finstore_mcp",
	"store/TestBootstrapRestoresSettingsTheMCPRoleChangedForItself":    "changes the settings of finstore_mcp",
	"store/TestBootstrapRestoresTheMCPRoleAttributes":                  "changes the attributes of finstore_mcp",
	"store/TestBootstrapTurnsJITOffForNewSessions":                     "creates a role, and needs a database bootstrap has not run on",
	"store/TestEnableMCPLoginNeedsBootstrapFirst":                      "needs a server without finstore_mcp",
	"store/TestEnableMCPLoginWithAndWithoutAPasswordSurvivesBootstrap": "turns the finstore_mcp login on and off",
	"store/TestMigrateFailsNamingTheMissingMCPRole":                    "drops finstore_mcp",
	"store/TestMigrateYieldsGooseStatementSpans":                       "needs a database no migration has run on",
	"store/TestReaderLimitsHoldWhateverTheRoleSettingsSay":             "changes the settings of finstore_mcp",
	"store/TestReaderTimesOutAtFifteenSeconds":                         "changes the settings of finstore_mcp",
	"store/TestReaderTransactionIsReadOnlyWhateverTheRoleDefaultSays":  "changes the settings of finstore_mcp",
	"store/TestRestoreWithPrivilegesFailsOnGrantsToOtherRoles":         "creates roles, and restores into a server without them",
	"store/TestRestoreWithoutPrivilegesSurvivesGrantsToOtherRoles":     "creates roles, and restores into a server without them",
	"testpg/TestACloneMatchesADatabaseMigratedFromEmpty":               "compares a clone with a database set up on an empty server",
}

// testPackage is the directory name of the package under test: go test runs a test binary there.
var testPackage = func() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	return filepath.Base(dir)
}()

// checkPrivate returns an error unless the top-level test of name, in package directory pkg, may
// start a private server.
func checkPrivate(pkg, name string) error {
	top, _, _ := strings.Cut(name, "/")
	if key := pkg + "/" + top; privateServers[key] == "" {
		return fmt.Errorf("%s starts its own PostgreSQL server: use testpg.Migrated, or list it with the reason in privateServers (internal/testpg/private.go)", key)
	}
	return nil
}
