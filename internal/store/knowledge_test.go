package store

import (
	"path/filepath"
	"testing"
)

func TestHybridKnowledgeSearchCJKBigramAndMultiTermRanking(t *testing.T) {
	db, err := OpenSQLite(filepath.Join(t.TempDir(), "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.UpsertKnowledgeDoc(KnowledgeDoc{
		Title:       "产品维护手册.pdf",
		ArchivePath: "archive/2026-12/产品维护手册.pdf",
		DocType:     "pdf",
		DocHash:     "hash-manual",
		Summary:     "设备维护手册",
	}, []DocChunk{
		{ChunkIndex: 1, Locator: "page 1", Content: "第一章：常规巡检周期为每 30 天一次。"},
		{ChunkIndex: 2, Locator: "page 2", Content: "第五章：若系统触发散热告警超过 15 分钟，需检查风扇转速并清理滤网。"},
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = db.UpsertKnowledgeDoc(KnowledgeDoc{
		Title:       "系统术语表 V2.pdf",
		ArchivePath: "archive/2026-12/系统术语表 V2.pdf",
		DocType:     "pdf",
		DocHash:     "hash-glossary",
		Summary:     "中英文术语对照表",
	}, []DocChunk{
		{ChunkIndex: 1, Locator: "page 1", Content: "| Circuit Breaker | 熔断器 | Failover | 故障转移 |"},
		{ChunkIndex: 2, Locator: "page 2", Content: "| Snapshot | 快照 | Checksum | 校验和 |"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Fuzzy CJK phrase: "散热处理" shares bigram "散热" with "散热告警" and should recall page 2!
	hits, err := db.SearchKnowledge("散热处理", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].Locator != "page 2" || hits[0].Title != "产品维护手册.pdf" {
		t.Fatalf("expected fuzzy hit on 产品维护手册.pdf page 2, got %+v", hits)
	}

	// Mixed English + Chinese query with slightly different wording ("V2术语 熔断器") recalls page 1 first!
	hits2, err := db.SearchKnowledge("V2术语 熔断器", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits2) == 0 || hits2[0].Title != "系统术语表 V2.pdf" || hits2[0].Locator != "page 1" {
		t.Fatalf("expected ranked hit on glossary page 1, got %+v", hits2)
	}
}
