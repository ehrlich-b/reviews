package sync

// HistoryDays is how far back the router looks for who reviews what.
const HistoryDays = 90

// SetHistoryRepos names the repos whose review history the router uses (the nag's policy repos). None: no history.
func (s *Syncer) SetHistoryRepos(repos []string) {
	s.historyRepos = map[string]bool{}
	for _, r := range repos {
		s.historyRepos[r] = true
	}
}
