package nag

import (
	"strings"
	"testing"
	"time"
)

// A split batch's "from previous days" stays truthful: erin was listed ABC-1234 yesterday, said "I'll review this"
// on catalog#2037 alone and let the rest pass. catalog#2037 stays hers; cms#2036 and connect#2038 move on to carol. Her
// page and her DM must say so, not list all three as "still yours" (nor move the whole batch and say "moved on to
// carol").
func TestAckOnePRMissTheRestListsTruthfully(t *testing.T) {
	l := map[string][]string{}
	for _, pr := range groupPRs() {
		l[pr.key()+"|erin"] = []string{"2026-11-02"}
	}
	p := groupPlanner(l)
	p.History = l
	p.Acked = map[string]time.Time{"acme/catalog#2037|erin": tuesday2pm.Add(-2 * time.Hour)}
	es := p.Plan(sizedGroup())
	if got := byRecipient(es); strings.Join(got["erin"], " ") != "acme/catalog#2037" || strings.Join(got["carol"], " ") != "acme/cms#2036 acme/connect#2038" {
		t.Fatalf("routing: %v", got)
	}
	lists := p.Lists("erin", es)
	var prev []string
	for _, b := range lists.Previous {
		var names []string
		for _, pr := range b.PRs {
			names = append(names, pr.Name)
		}
		prev = append(prev, strings.Join(names, ",")+": "+b.Status)
	}
	if strings.Join(prev, " | ") != "catalog#2037: still yours | cms#2036,connect#2038: moved on to carol" {
		t.Fatalf("erin's previous days: %q", prev)
	}
	msg := dmFor(p, es, "erin", Links{BaseURL: "https://r", Now: tuesday2pm})
	if !strings.Contains(msg, "<u|catalog#2037> (open 8.4 days) · tier standard · still yours") ||
		!strings.Contains(msg, "<u|cms#2036>, <u|connect#2038> (open 8.4 days) · tier standard · moved on to carol") ||
		!strings.Contains(msg, "from previous days: 2*") {
		t.Fatalf("erin's DM:\n%s", msg)
	}
}
