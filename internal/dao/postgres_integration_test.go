//go:build integration

package dao

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"ragflow/internal/entity"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestMetadataRoundTrip(t *testing.T) {
	for _, test := range []struct {
		name string
		env  string
		open func(string) gorm.Dialector
	}{
		{"postgres", "RAGFLOW_TEST_PG_DSN", func(dsn string) gorm.Dialector {
			return postgresDialector{Dialector: postgres.Open(dsn).(*postgres.Dialector)}
		}},
		{"mysql", "RAGFLOW_TEST_MYSQL_DSN", newMigrationAwareDialector},
	} {
		t.Run(test.name, func(t *testing.T) {
			dsn := os.Getenv(test.env)
			if dsn == "" {
				t.Skipf("%s is unset", test.env)
			}
			db, err := gorm.Open(test.open(dsn), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := RunMigrations(ctx, db); err != nil {
				t.Fatal(err)
			}
			if err := db.AutoMigrate(&entity.User{}, &entity.Knowledgebase{}, &entity.UserCanvas{}, &entity.UserCanvasVersion{},
				&entity.Document{}, &entity.IngestionTask{}, &entity.IngestionTaskLog{}, &entity.API4Conversation{}, &entity.Chat{}); err != nil {
				t.Fatal(err)
			}
			if test.name == "postgres" {
				if err := migratePostgresIndexes(ctx, db); err != nil {
					t.Fatal(err)
				}
			}
			tx := db.Begin()
			defer tx.Rollback()
			user := entity.User{ID: "rsi222-test-user", Nickname: "RSI test", Email: "rsi222-test@example.invalid"}
			users := NewUserDAO()
			if err := users.Create(ctx, tx, &user); err != nil {
				t.Fatal(err)
			}
			got, err := users.GetByEmail(ctx, tx, "RSI222-TEST@example.invalid")
			if err != nil || got.ID != user.ID {
				t.Fatalf("case-insensitive user lookup: %v", err)
			}
			got.Nickname = "Updated"
			if err := users.Update(ctx, tx, got); err != nil {
				t.Fatal(err)
			}
			if err := users.DeleteByID(ctx, tx, user.ID); err != nil {
				t.Fatal(err)
			}
			status := "1"
			kb := entity.Knowledgebase{ID: "rsi222-test-kb", TenantID: user.ID, Name: "Mixed Case",
				EmbdID: "test", CreatedBy: user.ID, Status: &status}
			if err := tx.Create(&kb).Error; err != nil {
				t.Fatal(err)
			}
			exists, err := NewKnowledgebaseDAO().NameExists(ctx, tx, user.ID, "mixed case")
			if err != nil || !exists {
				t.Fatalf("case-insensitive dataset lookup: exists=%v err=%v", exists, err)
			}
			if err := tx.Transaction(func(save *gorm.DB) error {
				duplicate := kb
				duplicate.ID = "rsi222-test-kb-duplicate"
				duplicate.Name = "mixed case"
				return save.Create(&duplicate).Error
			}); err == nil {
				t.Fatal("case-insensitive dataset uniqueness accepted a duplicate")
			}
			title := "Canvas Case"
			canvas := entity.UserCanvas{ID: "rsi222-test-canvas", UserID: user.ID,
				Title: &title, CanvasCategory: "agent_canvas"}
			if err := tx.Create(&canvas).Error; err != nil {
				t.Fatal(err)
			}
			exists, err = NewUserCanvasDAO().TitleExists(ctx, tx, user.ID, "agent_canvas", "canvas case", "")
			if err != nil || !exists {
				t.Fatalf("case-insensitive canvas lookup: exists=%v err=%v", exists, err)
			}
			if err := tx.Transaction(func(save *gorm.DB) error {
				duplicate := canvas
				duplicate.ID = "rsi222-test-canvas-duplicate"
				otherTitle := "canvas case"
				duplicate.Title = &otherTitle
				return save.Create(&duplicate).Error
			}); err == nil {
				t.Fatal("case-insensitive canvas uniqueness accepted a duplicate")
			}
			version := entity.UserCanvasVersion{ID: "rsi222-test-version", UserCanvasID: canvas.ID, Release: true}
			if err := tx.Create(&version).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := NewUserCanvasVersionDAO().GetLatestReleased(ctx, tx, canvas.ID); err != nil {
				t.Fatalf("released canvas lookup: %v", err)
			}
			if times, err := NewUserCanvasVersionDAO().GetLatestReleaseTimes(ctx, tx, []string{canvas.ID}); err != nil || len(times) != 1 {
				t.Fatalf("grouped release times: %v, %v", times, err)
			}
			if _, err := NewKnowledgebaseDAO().GetOwnerFilter(ctx, tx, []string{user.ID}, user.ID); err != nil {
				t.Fatalf("grouped dataset owners: %v", err)
			}
			if _, err := NewUserCanvasDAO().GetOwnerFilter(ctx, tx, []string{user.ID}, user.ID); err != nil {
				t.Fatalf("grouped canvas owners: %v", err)
			}
			if _, err := NewUserCanvasDAO().GetCategoryFilter(ctx, tx, []string{user.ID}, user.ID); err != nil {
				t.Fatalf("grouped canvas categories: %v", err)
			}
			if _, err := NewDocumentDAO().GetParsingStatusByKBID(ctx, tx, kb.ID); err != nil {
				t.Fatalf("grouped document status: %v", err)
			}
			if _, err := NewIngestionTaskLogDAO().LatestEventsByPipelineLogIDs(ctx, tx, []string{"rsi222-test-run"}); err != nil {
				t.Fatalf("grouped latest ingestion events: %v", err)
			}
			if _, err := NewIngestionTaskLogDAO().AggregateProgressByPipelineLogID(ctx, tx, "rsi222-test-run", 0); err != nil {
				t.Fatalf("grouped ingestion progress: %v", err)
			}
			if _, err := NewAPI4ConversationDAO().Stats(ctx, tx, user.ID, "2000-01-01", "2099-01-01", nil); err != nil {
				t.Fatalf("grouped conversation stats: %v", err)
			}
			if _, err := NewCanvasTemplateDAO().GetAll(ctx, tx); err != nil {
				t.Fatalf("read-only canvas templates: %v", err)
			}
			if _, err := NewLLMDAO().GetAll(ctx, tx); err != nil {
				t.Fatalf("read-only LLM catalog: %v", err)
			}
			if _, err := NewLLMFactoryDAO().GetAllValid(ctx, tx); err != nil {
				t.Fatalf("read-only LLM factory catalog: %v", err)
			}
			session := entity.ChatSession{ID: "rsi222-test-session", DialogID: "rsi222-test-chat",
				Message: json.RawMessage(`[{"role":"assistant","content":"hello"}]`), Reference: json.RawMessage(`[]`)}
			if err := NewChatSessionDAO().Create(ctx, tx, &session); err != nil {
				t.Fatalf("create chat session: %v", err)
			}
			if _, err := NewChatSessionDAO().GetByID(ctx, tx, session.ID); err != nil {
				t.Fatalf("get chat session: %v", err)
			}
		})
	}
}
