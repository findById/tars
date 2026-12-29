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
		Title:       "房屋租赁合同.pdf",
		ArchivePath: "archive/2026-12/房屋租赁合同.pdf",
		DocType:     "pdf",
		DocHash:     "hash-lease",
		Summary:     "租赁合同",
	}, []DocChunk{
		{ChunkIndex: 1, Locator: "page 1", Content: "第一条：月租金为 8000 元，押一付三。"},
		{ChunkIndex: 2, Locator: "page 2", Content: "第五条：若乙方逾期支付租金超过 15 日，需按月租金 20% 支付违约金并赔偿相应损失。"},
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = db.UpsertKnowledgeDoc(KnowledgeDoc{
		Title:       "新概念 3A词汇U7-U9.pdf",
		ArchivePath: "archive/2026-12/新概念 3A词汇U7-U9.pdf",
		DocType:     "pdf",
		DocHash:     "hash-3a",
		Summary:     "Unit 7-9 单词表",
	}, []DocChunk{
		{ChunkIndex: 1, Locator: "page 1", Content: "| Speakers' Corner | 演讲角 | scarf | 围巾，头巾 |"},
		{ChunkIndex: 2, Locator: "page 2", Content: "| amazing | 令人称奇的 | stone | 石头 |"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Fuzzy CJK phrase: "违约责任" shares bigram "违约" with "违约金" and should recall page 2!
	hits, err := db.SearchKnowledge("违约责任", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].Locator != "page 2" || hits[0].Title != "房屋租赁合同.pdf" {
		t.Fatalf("expected fuzzy hit on 房屋租赁合同.pdf page 2, got %+v", hits)
	}

	// Mixed English + Chinese query with slightly different wording ("3A单词 演讲角") recalls page 1 first!
	hits2, err := db.SearchKnowledge("3A单词 演讲角", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits2) == 0 || hits2[0].Title != "新概念 3A词汇U7-U9.pdf" || hits2[0].Locator != "page 1" {
		t.Fatalf("expected ranked hit on 3A page 1, got %+v", hits2)
	}
}
