package offload

import (
	"fmt"
	"strings"
)

// KeyRefusal says why a stored file that needs these keys can't be relied on,
// and what to do about it: both are empty when the key file holds and the last
// kit check lists each. status.KeyRefusal returns the one to pass.
type KeyRefusal func(needed []string) (summary, advice string)

// orNoKeys is refusal, or one that counts on no key when there is none.
func orNoKeys(refusal KeyRefusal) KeyRefusal {
	if refusal != nil {
		return refusal
	}
	return func([]string) (string, string) {
		return "needs a key, and no key file was read", "run offload through `squirrel offload`"
	}
}

// recordVerdict is what the verified records of one content on one target are
// worth.
type recordVerdict struct {
	counts bool
	// needs, summary and advice are of the last record that keys keep from
	// counting. They are set when no record counts.
	needs           []string
	summary, advice string
}

// judgeRecords judges the verified records of one content on one target, each
// given as the keys its stored file needs. A record counts when refusal passes
// those keys. On a target the config declares encrypted it also has to need one.
func judgeRecords(proofs [][]string, encrypted bool, refusal KeyRefusal) recordVerdict {
	var out recordVerdict
	for _, needed := range proofs {
		if len(needed) == 0 {
			if !encrypted {
				return recordVerdict{counts: true}
			}
			continue
		}
		summary, advice := refusal(needed)
		if summary == "" {
			return recordVerdict{counts: true}
		}
		out = recordVerdict{needs: needed, summary: summary, advice: advice}
	}
	return out
}

// keyFailure refuses a target on which keys keep every verified record of a
// content from counting.
func keyFailure(target string, records recordVerdict) (Failure, bool) {
	if records.summary == "" {
		return Failure{}, false
	}
	return Failure{
		Target: target, Kind: FailureKeyMissing, Summary: records.summary, Advice: records.advice,
		Detail: fmt.Sprintf("the stored file needs %s", strings.Join(records.needs, ", ")),
	}, true
}
