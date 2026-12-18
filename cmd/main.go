package main

import (
	"log"
	"net/http"

	"github.com/avantifellows/nex-gen-cms/config"
	"github.com/avantifellows/nex-gen-cms/di"
	"github.com/avantifellows/nex-gen-cms/internal/auth"
	"github.com/avantifellows/nex-gen-cms/internal/constants"
	"github.com/avantifellows/nex-gen-cms/internal/handlers"
	"github.com/avantifellows/nex-gen-cms/internal/middleware"
)

func main() {
	// Load .env before DI so the OAuth + DB pool can read their env vars at construction time.
	// setup() also calls LoadEnv (via the mockable ConfigLoader interface) so tests stay unchanged;
	// godotenv.Load is a no-op the second time around.
	config.LoadEnv(new(config.Env))

	mux := http.NewServeMux()
	appComponentPtr, err := di.NewAppComponent()
	if err != nil {
		log.Fatalf("startup: %v", err)
	}

	setup(new(Config), mux, appComponentPtr)

	// Paths that don't require a session cookie.
	exceptions := []string{
		"/login",
		"/favicon.ico",
		"/web/static/css/output.css",
		"/auth/google/start",
		"/auth/google/callback",
		"/dev-login",
		// Service-to-service JSON APIs — guarded by CMS_SERVICE_TOKEN instead (see setup()).
		"/api/service/tests",
		"/api/service/test",
		"/api/service/test-pdf",
	}

	addr := "0.0.0.0:8080"
	log.Printf("listening on %s", addr)
	if err := http.ListenAndServe(addr, middleware.RequireLogin(mux, exceptions...)); err != nil {
		log.Fatalf("server: %v", err)
	}
}

type ConfigLoader interface {
	LoadEnv(loader config.EnvLoader)
}

type Config struct{}

func (c *Config) LoadEnv(loader config.EnvLoader) {
	config.LoadEnv(loader)
}

type MuxHandler interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(string, func(http.ResponseWriter, *http.Request))
}

// editor and admin are short aliases to keep the route table readable.
func editor(h http.HandlerFunc) http.HandlerFunc {
	return middleware.RequireRoleFunc(auth.RoleEditor, h)
}
func admin(h http.HandlerFunc) http.HandlerFunc {
	return middleware.RequireRoleFunc(auth.RoleAdmin, h)
}

func setup(configLoader ConfigLoader, muxHandler MuxHandler, appComponentPtr *di.AppComponent) {
	constants.InitRuntimeConstant()
	configLoader.LoadEnv(new(config.Env))

	muxHandler.Handle("/web/", appComponentPtr.CssPathHandler)

	muxHandler.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		http.NotFound(w, r)
	})
	muxHandler.HandleFunc("/favicon.ico", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	loginHandler := appComponentPtr.LoginHandler
	muxHandler.HandleFunc("/login", loginHandler.Login)
	muxHandler.HandleFunc("/logout", loginHandler.Logout)
	muxHandler.HandleFunc("/auth/google/start", loginHandler.StartGoogleAuth)
	muxHandler.HandleFunc("/auth/google/callback", loginHandler.GoogleCallback)
	// Dev-only bypass — guarded inside the handler by DEV_LOGIN_EMAIL being unset.
	muxHandler.HandleFunc("/dev-login", loginHandler.DevLogin)

	muxHandler.HandleFunc("/home", handlers.GenericHandler)

	// Admin user management
	adminUsers := appComponentPtr.AdminUsersHandler
	muxHandler.HandleFunc("/admin/users", admin(adminUsers.List))
	muxHandler.HandleFunc("/admin/users/create", admin(adminUsers.Create))
	muxHandler.HandleFunc("/admin/users/active", admin(adminUsers.SetActive))
	muxHandler.HandleFunc("/admin/users/role", admin(adminUsers.UpdateRole))

	chaptersHandler := appComponentPtr.ChaptersHandler
	muxHandler.HandleFunc("/chapters", chaptersHandler.LoadChapters)
	muxHandler.HandleFunc("/api/curriculums", appComponentPtr.CurriculumsHandler.GetCurriculums)
	muxHandler.HandleFunc("/api/grades", appComponentPtr.GradesHandler.GetGrades)
	muxHandler.HandleFunc("/api/subjects", appComponentPtr.SubjectsHandler.GetSubjects)
	muxHandler.HandleFunc("/api/skills", appComponentPtr.SkillsHandler.GetSkills)

	muxHandler.HandleFunc("/api/chapters", chaptersHandler.GetChapters)
	muxHandler.HandleFunc("/add-chapter", admin(chaptersHandler.OpenAddChapter))
	muxHandler.Handle("/edit-chapter", middleware.RequireHTMX(middleware.RequireRole(auth.RoleAdmin, http.HandlerFunc(chaptersHandler.EditChapter))))
	muxHandler.HandleFunc("/update-chapter", admin(chaptersHandler.UpdateChapter))
	muxHandler.HandleFunc("/create-chapter", admin(chaptersHandler.AddChapter))
	muxHandler.HandleFunc("/archive-chapter", admin(chaptersHandler.ArchiveChapter))
	muxHandler.HandleFunc("/chapter", chaptersHandler.GetChapter)
	muxHandler.HandleFunc("/chapter/tests", chaptersHandler.LoadChapterTests)
	muxHandler.HandleFunc("/topics", chaptersHandler.LoadTopics)
	muxHandler.HandleFunc("/api/topics", chaptersHandler.GetTopics)
	muxHandler.HandleFunc("/chapter/resources", chaptersHandler.LoadResources)

	topicsHandler := appComponentPtr.TopicsHandler
	muxHandler.HandleFunc("/add-topic", admin(topicsHandler.OpenAddTopic))
	muxHandler.HandleFunc("/create-topic", admin(topicsHandler.AddTopic))
	muxHandler.HandleFunc("/archive-topic", admin(topicsHandler.ArchiveTopic))
	muxHandler.Handle("/edit-topic", middleware.RequireHTMX(middleware.RequireRole(auth.RoleAdmin, http.HandlerFunc(topicsHandler.EditTopic))))
	muxHandler.HandleFunc("/update-topic", admin(topicsHandler.UpdateTopic))
	muxHandler.HandleFunc("/topic", topicsHandler.GetTopic)
	muxHandler.HandleFunc("/topic/resources", topicsHandler.LoadResources)

	resourcesHandler := appComponentPtr.ResourcesHandler
	muxHandler.HandleFunc("/add-resource", admin(resourcesHandler.OpenAddResource))
	muxHandler.HandleFunc("/create-resource", admin(resourcesHandler.AddResource))
	muxHandler.HandleFunc("/api/resources", resourcesHandler.GetResources)
	muxHandler.Handle("/edit-resource", middleware.RequireHTMX(middleware.RequireRole(auth.RoleAdmin, http.HandlerFunc(resourcesHandler.EditResource))))
	muxHandler.HandleFunc("/update-resource", admin(resourcesHandler.UpdateResource))
	muxHandler.HandleFunc("/delete-resource", admin(resourcesHandler.DeleteResource))
	muxHandler.HandleFunc("/toggle-resource-active", admin(resourcesHandler.ToggleResourceActive))
	muxHandler.HandleFunc("/resources/move-resource", editor(resourcesHandler.LoadMoveResources))
	muxHandler.HandleFunc("/move-resource", editor(resourcesHandler.MoveResource))

	conceptsHandler := appComponentPtr.ConceptsHandler
	muxHandler.HandleFunc("/api/concepts", conceptsHandler.GetConcepts)

	testsHandler := appComponentPtr.TestsHandler
	muxHandler.HandleFunc("/tests", testsHandler.LoadTests)
	muxHandler.HandleFunc("/api/tests", testsHandler.GetTests)
	muxHandler.HandleFunc("/api/chapter-tests", testsHandler.GetChapterTests)
	muxHandler.HandleFunc("/api/search-tests", testsHandler.GetSearchTests)
	muxHandler.HandleFunc("/api/test-sequence-options", testsHandler.GetTestSequenceOptions)
	muxHandler.HandleFunc("/test", testsHandler.GetTest)
	muxHandler.HandleFunc("/api/test/problems", testsHandler.GetTestProblems)
	muxHandler.HandleFunc("/tests/download-modal", testsHandler.GetDownloadModal)
	muxHandler.HandleFunc("/tests/copy-link-modal", testsHandler.GetCopyLinkModal)
	muxHandler.HandleFunc("/api/test/subjectwise-problems", testsHandler.GetSubjectwiseTestProblems)
	muxHandler.HandleFunc("/tests/add-test", editor(testsHandler.AddTest))
	muxHandler.HandleFunc("/add-question-to-test", editor(testsHandler.AddQuestionToTest))
	muxHandler.HandleFunc("/create-test", editor(testsHandler.CreateTest))
	muxHandler.HandleFunc("/tests/edit-test", editor(testsHandler.EditTest))
	muxHandler.Handle("/tests/add-test-dialog", middleware.RequireHTMX(middleware.RequireRole(auth.RoleEditor, http.HandlerFunc(testsHandler.AddTestModal))))
	muxHandler.HandleFunc("/add-curriculum-grade-selects", editor(testsHandler.AddCurriculumGradeDropdowns))
	muxHandler.HandleFunc("/update-test", editor(testsHandler.UpdateTest))
	muxHandler.HandleFunc("/update-test-subject", editor(testsHandler.UpdateTestSubject))
	muxHandler.HandleFunc("/archive-test", admin(testsHandler.ArchiveTest))
	muxHandler.HandleFunc("/lock-test", admin(testsHandler.LockTest))
	muxHandler.HandleFunc("/download-pdf", testsHandler.DownloadPdf)
	muxHandler.HandleFunc("/tests/copy-test", editor(testsHandler.CopyTest))
	muxHandler.HandleFunc("/tests/validate-test", testsHandler.ValidateTest)

	// Service-to-service JSON APIs for session creation (af_lms, quiz-creator). Guarded by
	// CMS_SERVICE_TOKEN (bearer), not the Google-OIDC session — so they are also listed in
	// RequireLogin's exceptions in main().
	muxHandler.HandleFunc("/api/service/tests", middleware.RequireServiceTokenFunc(testsHandler.GetTestsJSON))
	muxHandler.HandleFunc("/api/service/test", middleware.RequireServiceTokenFunc(testsHandler.GetAssembledTestJSON))
	// Service PDF: the same generator behind /download-pdf (type=questions|questions_with_answers|answers),
	// exposed under the service token so af_lms can offer question/answer PDFs on CMS sessions.
	muxHandler.HandleFunc("/api/service/test-pdf", middleware.RequireServiceTokenFunc(testsHandler.DownloadPdf))

	problemsHandler := appComponentPtr.ProblemsHandler
	muxHandler.HandleFunc("/problems", problemsHandler.LoadProblems)
	muxHandler.HandleFunc("/problem", problemsHandler.GetProblem)
	muxHandler.HandleFunc("/api/question-bank/problems", problemsHandler.GetQuestionBankProblems)
	muxHandler.HandleFunc("/api/chapter/problems", problemsHandler.GetChapterProblems)
	muxHandler.HandleFunc("/chapter/problems", problemsHandler.LoadChapterProblems)
	muxHandler.HandleFunc("/chapter/add-problem", editor(problemsHandler.AddProblem))
	muxHandler.Handle("/chapter/add-problem-dialog", middleware.RequireHTMX(middleware.RequireRole(auth.RoleEditor, http.HandlerFunc(problemsHandler.LoadAddProblemDialog))))
	muxHandler.HandleFunc("/chapter/bulk-upload", editor(problemsHandler.BulkUploadProblems))
	muxHandler.HandleFunc("/chapter/bulk-upload/progress", editor(problemsHandler.BulkUploadProgress))
	muxHandler.HandleFunc("/chapter/bulk-upload/save", editor(problemsHandler.SaveBulkUploadProblems))
	muxHandler.HandleFunc("/chapter/bulk-upload/save/progress", editor(problemsHandler.BulkUploadSaveProgress))
	muxHandler.HandleFunc("/chapter/copy-problem", editor(problemsHandler.CopyProblem))
	muxHandler.Handle("/chapter/copy-problem-dialog", middleware.RequireHTMX(middleware.RequireRole(auth.RoleEditor, http.HandlerFunc(problemsHandler.LoadCopyProblemDialog))))
	muxHandler.HandleFunc("/chapter/add-problem/add-topic-dialog", editor(problemsHandler.AddTopicModal))
	muxHandler.HandleFunc("/create-problem", editor(problemsHandler.CreateProblem))
	muxHandler.HandleFunc("/create-problems", editor(problemsHandler.CreateProblems))
	muxHandler.HandleFunc("/problems/edit-problem", editor(problemsHandler.EditProblem))
	muxHandler.HandleFunc("/update-problem", editor(problemsHandler.UpdateProblem))
	muxHandler.HandleFunc("/archive-problem", editor(problemsHandler.ArchiveProblem))
	muxHandler.HandleFunc("/api/search-problems", problemsHandler.GetSearchProblems)
	muxHandler.HandleFunc("/problems/test-associations", problemsHandler.LoadTestAssociations)
	muxHandler.HandleFunc("/problems/move-problems", editor(problemsHandler.LoadMoveProblems))
	muxHandler.HandleFunc("/move-problems", editor(problemsHandler.MoveProblems))

	tagsHandler := appComponentPtr.TagsHandler
	muxHandler.HandleFunc("/api/tags", tagsHandler.GetTags)

	examsHandler := appComponentPtr.ExamsHandler
	muxHandler.HandleFunc("/api/exams", examsHandler.GetExams)
}
