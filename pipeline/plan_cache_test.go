package pipeline

import (
	"strings"
	"testing"
)

func TestCachePlanRequiresExplicitVersionAndLiteralKey(t *testing.T) {
	valid := "version: 3\nstages: [build]\njobs:\n  - name: Compile\n    stage: build\n    cache_key: clang.22-v1\n    steps: [[make]]\n  - name: Check\n    stage: build\n    needs: [Compile]\n    steps: [[test, -d, src]]\n"
	plan, err := Parse([]byte(valid))
	if err != nil || plan.Version != CachePlanVersion || len(plan.Jobs) != 2 ||
		plan.Jobs[0].CacheKey != "clang.22-v1" || plan.Jobs[1].CacheKey != "" {
		t.Fatalf("cache assignment is not a bounded optional property of a named v3 job: %+v, %v", plan, err)
	}
	if CacheKeyDigest("") != "" || len(CacheKeyDigest(plan.Jobs[0].CacheKey)) != 64 {
		t.Fatal("cache key digest did not preserve absence or a bounded identity")
	}
	for _, malformed := range []string{
		strings.Replace(valid, "version: 3", "version: 2", 1),
		strings.Replace(valid, "    cache_key: clang.22-v1\n", "", 1),
		strings.Replace(valid, "clang.22-v1", "['clang']", 1),
		strings.Replace(valid, "clang.22-v1", "01", 1),
		strings.Replace(valid, "clang.22-v1", "''", 1),
		strings.Replace(valid, "clang.22-v1", "clang/path", 1),
		strings.Replace(valid, "clang.22-v1", strings.Repeat("x", 65), 1),
		strings.Replace(valid, "    cache_key: clang.22-v1", "    cache_key: clang.22-v1\n    cache_key: clang2", 1),
	} {
		if _, err := Parse([]byte(malformed)); err == nil {
			t.Fatal("unsupported or ambiguous cache plan accepted")
		}
	}
}
