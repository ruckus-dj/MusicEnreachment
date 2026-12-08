package service

// SetGitHubTokenCheckerForTest replaces the checker on a single setup instance.
func SetGitHubTokenCheckerForTest(setup *SetupService, checker GitHubTokenChecker) {
	setup.githubTokenChecker = checker
}
