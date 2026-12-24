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

// keyFailure refuses a target on which every verified fingerprint of a content
// is that of a file needing a key that can't be counted on. A file that needs
// none counts only on a target the config does not declare encrypted.
func (g *gate) keyFailure(target string, proofs [][]string) (Failure, bool) {
	var refusal Failure
	for _, needed := range proofs {
		if len(needed) == 0 {
			if !g.encrypted[target] {
				return Failure{}, false
			}
			continue
		}
		summary, advice := g.keyRefusal(needed)
		if summary == "" {
			return Failure{}, false
		}
		refusal = Failure{
			Target: target, Kind: FailureKeyMissing, Summary: summary, Advice: advice,
			Detail: fmt.Sprintf("the stored file needs %s", strings.Join(needed, ", ")),
		}
	}
	return refusal, refusal.Kind != ""
}
