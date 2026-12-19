package blog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/smhanov/llmhub"
)

const (
	TaskStatusPending   = "pending"
	TaskStatusRunning   = "running"
	TaskStatusCompleted = "completed"
	TaskStatusFailed    = "failed"

	TaskTypeGenerateDescription = "generate_description"
	TaskTypeGenerateTags        = "generate_tags"
	TaskTypePostProcessing      = "post_processing"
	TaskTypeImportImages        = "import_images"
	TaskTypeSpamRecheck         = "spam_recheck"

	// spamRecheckPageSize is the ListCommentsForModeration page size used
	// while enumerating comments for a spam re-check.
	spamRecheckPageSize = 200
	// defaultSpamRecheckMaxComments is the default bound on how many comments
	// a single spam_recheck task processes (Config.SpamRecheckBatchLimit).
	defaultSpamRecheckMaxComments = 1000
	// defaultSpamRecheckWorkers is the default number of concurrent LLM spam
	// checks per task (Config.SpamRecheckConcurrency).
	defaultSpamRecheckWorkers = 4
)

func (s *service) spamRecheckBatchLimit() int {
	if s.cfg.SpamRecheckBatchLimit > 0 {
		return s.cfg.SpamRecheckBatchLimit
	}
	return defaultSpamRecheckMaxComments
}

func (s *service) spamRecheckWorkers() int {
	if s.cfg.SpamRecheckConcurrency > 0 {
		return s.cfg.SpamRecheckConcurrency
	}
	return defaultSpamRecheckWorkers
}

// ---------------------------------------------------------------------------
// Task runner
// ---------------------------------------------------------------------------

// taskRunner manages background processing of persisted async tasks.
type taskRunner struct {
	svc    *service
	notify chan struct{}
}

func newTaskRunner(svc *service) *taskRunner {
	return &taskRunner{
		svc:    svc,
		notify: make(chan struct{}, 1),
	}
}

// start resets any interrupted tasks and begins the processing loop.
func (tr *taskRunner) start() {
	ctx := context.Background()
	if err := tr.svc.store.ResetRunningTasks(ctx); err != nil {
		log.Printf("tasks: failed to reset running tasks: %v", err)
	}

	go tr.run()
}

// nudge signals the runner that new work is available.
func (tr *taskRunner) nudge() {
	select {
	case tr.notify <- struct{}{}:
	default:
	}
}

func (tr *taskRunner) run() {
	// Process anything already queued from a previous run.
	tr.processPending()

	for range tr.notify {
		tr.processPending()
	}
}

func (tr *taskRunner) processPending() {
	ctx := context.Background()
	for {
		tasks, err := tr.svc.store.ListPendingTasks(ctx)
		if err != nil {
			log.Printf("tasks: list pending: %v", err)
			return
		}
		if len(tasks) == 0 {
			return
		}
		for _, task := range tasks {
			tr.processTask(ctx, task)
		}
	}
}

func (tr *taskRunner) processTask(ctx context.Context, task Task) {
	task.Status = TaskStatusRunning
	task.UpdatedAt = time.Now().UTC()
	if err := tr.svc.store.UpdateTask(ctx, &task); err != nil {
		log.Printf("tasks: mark running id=%s: %v", task.ID, err)
		return
	}

	log.Printf("tasks: start id=%s type=%s", task.ID, task.TaskType)
	start := time.Now()

	var err error
	switch task.TaskType {
	case TaskTypeGenerateDescription:
		err = tr.svc.processGenerateDescription(ctx, &task)
	case TaskTypeGenerateTags:
		err = tr.svc.processGenerateTags(ctx, &task)
	case TaskTypePostProcessing:
		err = tr.svc.processPostProcessing(ctx, &task)
	case TaskTypeImportImages:
		err = tr.svc.processImportImages(ctx, &task)
	case TaskTypeSpamRecheck:
		err = tr.svc.processSpamRecheck(ctx, &task)
	default:
		err = fmt.Errorf("unknown task type: %s", task.TaskType)
	}

	if err != nil {
		log.Printf("tasks: failed id=%s type=%s dt=%s err=%v", task.ID, task.TaskType, time.Since(start), err)
		task.Status = TaskStatusFailed
		errMsg := err.Error()
		task.ErrorMessage = &errMsg
	} else {
		log.Printf("tasks: done id=%s type=%s dt=%s", task.ID, task.TaskType, time.Since(start))
		task.Status = TaskStatusCompleted
	}

	task.UpdatedAt = time.Now().UTC()
	if updateErr := tr.svc.store.UpdateTask(ctx, &task); updateErr != nil {
		log.Printf("tasks: update id=%s: %v", task.ID, updateErr)
	}
}

// ---------------------------------------------------------------------------
// Task queueing helpers
// ---------------------------------------------------------------------------

func (s *service) queueDescriptionGeneration(postID string) {
	payload, _ := json.Marshal(map[string]string{"post_id": postID})
	task := Task{
		ID:       generateID(),
		TaskType: TaskTypeGenerateDescription,
		Status:   TaskStatusPending,
		Payload:  string(payload),
		Result:   "{}",
	}
	if err := s.store.CreateTask(context.Background(), &task); err != nil {
		log.Printf("tasks: queue description post=%s: %v", postID, err)
		return
	}
	s.tasks.nudge()
}

func (s *service) queueTagGeneration(postID string) {
	payload, _ := json.Marshal(map[string]string{"post_id": postID})
	task := Task{
		ID:       generateID(),
		TaskType: TaskTypeGenerateTags,
		Status:   TaskStatusPending,
		Payload:  string(payload),
		Result:   "{}",
	}
	if err := s.store.CreateTask(context.Background(), &task); err != nil {
		log.Printf("tasks: queue tags post=%s: %v", postID, err)
		return
	}
	s.tasks.nudge()
}

func (s *service) queuePostProcessing(reason string) {
	payload, _ := json.Marshal(map[string]string{"reason": reason})
	task := Task{
		ID:       generateID(),
		TaskType: TaskTypePostProcessing,
		Status:   TaskStatusPending,
		Payload:  string(payload),
		Result:   "{}",
	}
	if err := s.store.CreateTask(context.Background(), &task); err != nil {
		log.Printf("tasks: queue post processing reason=%s: %v", reason, err)
		return
	}
	s.tasks.nudge()
}

func (s *service) queueSpamRecheck(reason string) {
	s.enqueueSpamRecheck(reason, false)
}

// queueSpamRecheckForce queues a re-check of every approved and pending
// comment, including ones that already carry a clean spam stamp. Use this to
// re-validate comments after fixing the AI provider or classifier.
func (s *service) queueSpamRecheckForce(reason string) string {
	return s.enqueueSpamRecheck(reason, true)
}

func (s *service) enqueueSpamRecheck(reason string, force bool) string {
	payload, _ := json.Marshal(map[string]any{"reason": reason, "force": force})
	task := Task{
		ID:       generateID(),
		TaskType: TaskTypeSpamRecheck,
		Status:   TaskStatusPending,
		Payload:  string(payload),
		Result:   "{}",
	}
	if err := s.store.CreateTask(context.Background(), &task); err != nil {
		log.Printf("tasks: queue spam recheck reason=%s: %v", reason, err)
		return ""
	}
	s.tasks.nudge()
	return task.ID
}

func (s *service) queueImageImport(baseSiteURL string, postIDs []string) {
	payload, _ := json.Marshal(importImagesPayload{
		BaseSiteURL: baseSiteURL,
		PostIDs:     postIDs,
	})
	task := Task{
		ID:       generateID(),
		TaskType: TaskTypeImportImages,
		Status:   TaskStatusPending,
		Payload:  string(payload),
		Result:   "{}",
	}
	if err := s.store.CreateTask(context.Background(), &task); err != nil {
		log.Printf("tasks: queue image import: %v", err)
		return
	}
	s.tasks.nudge()
}

// ---------------------------------------------------------------------------
// Post processing (async task)
// ---------------------------------------------------------------------------

func (s *service) processPostProcessing(ctx context.Context, task *Task) error {
	var payload struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal([]byte(task.Payload), &payload)

	posts, err := s.store.ListAllPosts(ctx, 0, 0)
	if err != nil {
		return fmt.Errorf("load posts: %w", err)
	}
	log.Printf("tasks: post-processing start reason=%s posts=%d", strings.TrimSpace(payload.Reason), len(posts))
	if len(posts) == 0 {
		return nil
	}

	settings, err := s.store.GetAISettings(ctx)
	if err != nil {
		return fmt.Errorf("load ai settings: %w", err)
	}
	provider := dumbAISettings(settings)
	if provider == nil {
		log.Printf("tasks: post-processing skipped (ai not configured)")
		return nil
	}

	client, err := newLLMClient(*provider, false)
	if err != nil {
		return fmt.Errorf("create ai client: %w", err)
	}

	processed := 0
	filledDescriptions := 0
	filledTags := 0
	for _, post := range posts {
		content := strings.TrimSpace(post.ContentMarkdown)
		if content == "" {
			continue
		}

		missingDesc := strings.TrimSpace(post.MetaDescription) == ""
		missingTags := len(post.Tags) == 0
		if !missingDesc && !missingTags {
			continue
		}

		processed++
		log.Printf("tasks: post-processing post_id=%s missing_desc=%t missing_tags=%t", post.ID, missingDesc, missingTags)

		if missingDesc {
			prompt := buildDescriptionPrompt(post.Title, post.ContentMarkdown)
			aiCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			resp, err := client.Generate(aiCtx, prompt)
			cancel()
			if err != nil {
				log.Printf("tasks: post-processing description failed post_id=%s err=%v", post.ID, err)
			} else {
				description := parseDescriptionResponse(resp.Text())
				if description != "" {
					if err := s.updatePostDescription(ctx, post.ID, description); err != nil {
						log.Printf("tasks: post-processing update description failed post_id=%s err=%v", post.ID, err)
					} else {
						filledDescriptions++
					}
				}
			}
		}

		if missingTags {
			prompt := buildTaggingPrompt(post.Title, post.ContentMarkdown)
			aiCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			resp, err := client.Generate(aiCtx, prompt)
			cancel()
			if err != nil {
				log.Printf("tasks: post-processing tags failed post_id=%s err=%v", post.ID, err)
			} else {
				resultTags := parseTaggingResponse(resp.Text())
				if len(resultTags) > 0 {
					if err := s.store.SetPostTags(ctx, post.ID, resultTags); err != nil {
						log.Printf("tasks: post-processing set tags failed post_id=%s err=%v", post.ID, err)
					} else {
						filledTags++
					}
				}
			}
		}
	}

	log.Printf("tasks: post-processing done processed=%d descriptions=%d tags=%d", processed, filledDescriptions, filledTags)
	return nil
}

// ---------------------------------------------------------------------------
// Spam re-check (async task)
// ---------------------------------------------------------------------------

// processSpamRecheck spam-checks every comment that never got a real check
// (created while no LLM was configured) or whose last check failed. Comments
// a human explicitly approved are skipped because moderation always stamps
// SpamCheckedAt and clears SpamReason. Per-comment AI errors are logged and
// leave a failure marker so a later run retries them; only store-level
// failures fail the task.
func (s *service) processSpamRecheck(ctx context.Context, task *Task) error {
	var payload struct {
		Reason string `json:"reason"`
		Force  bool   `json:"force"`
	}
	_ = json.Unmarshal([]byte(task.Payload), &payload)

	settings, err := s.store.GetAISettings(ctx)
	if err != nil {
		return fmt.Errorf("load ai settings: %w", err)
	}
	provider := dumbAISettings(settings)
	if provider == nil {
		log.Printf("tasks: spam-recheck skipped (ai not configured)")
		return nil
	}

	log.Printf(
		"tasks: spam-recheck start reason=%s force=%t provider=%s model=%s",
		strings.TrimSpace(payload.Reason),
		payload.Force,
		strings.ToLower(strings.TrimSpace(provider.Provider)),
		strings.TrimSpace(provider.Model),
	)

	// Collect every candidate before checking so verdict writes cannot shift
	// pagination mid-pass (status changes move comments between filters).
	var eligible []Comment
	for _, status := range []string{"approved", "pending"} {
		comments, err := s.collectSpamRecheckCandidates(ctx, status, payload.Force)
		if err != nil {
			return fmt.Errorf("list comments status=%s: %w", status, err)
		}
		eligible = append(eligible, comments...)
	}

	if limit := s.spamRecheckBatchLimit(); len(eligible) > limit {
		log.Printf("tasks: spam-recheck truncating candidates %d -> %d", len(eligible), limit)
		eligible = eligible[:limit]
	}

	var checked int32
	var wg sync.WaitGroup
	sem := make(chan struct{}, s.spamRecheckWorkers())
	for _, comment := range eligible {
		wg.Add(1)
		sem <- struct{}{}
		go func(c Comment) {
			defer wg.Done()
			defer func() { <-sem }()
			s.recheckCommentSpam(ctx, c)
			n := atomic.AddInt32(&checked, 1)
			if n%100 == 0 {
				log.Printf("tasks: spam-recheck progress checked=%d/%d", n, len(eligible))
			}
		}(comment)
	}
	wg.Wait()

	log.Printf("tasks: spam-recheck done checked=%d", atomic.LoadInt32(&checked))
	return nil
}

// collectSpamRecheckCandidates pages through comments with the given status
// and returns those that still need a spam check. Pending comments are always
// eligible; approved comments must satisfy commentNeedsSpamCheck unless force
// is set, in which case every approved comment is returned.
func (s *service) collectSpamRecheckCandidates(ctx context.Context, status string, force bool) ([]Comment, error) {
	var eligible []Comment
	offset := 0
	for {
		comments, err := s.store.ListCommentsForModeration(ctx, status, spamRecheckPageSize, offset)
		if err != nil {
			return nil, err
		}
		for _, admin := range comments {
			if status == "approved" && !force && !commentNeedsSpamCheck(admin.Comment) {
				continue
			}
			eligible = append(eligible, admin.Comment)
		}
		if len(comments) < spamRecheckPageSize {
			break
		}
		offset += len(comments)
	}
	return eligible, nil
}

// recheckCommentSpam runs the spam check for one comment and applies the
// verdict. Missing posts are skipped; check failures keep the comment
// approved but marked for a later retry.
func (s *service) recheckCommentSpam(ctx context.Context, comment Comment) {
	post, err := s.store.GetPostByID(ctx, comment.PostID)
	if err != nil {
		log.Printf("tasks: spam-recheck load post failed comment_id=%s post_id=%s err=%v", comment.ID, comment.PostID, err)
		return
	}
	if post == nil {
		log.Printf("tasks: spam-recheck skipped (post missing) comment_id=%s post_id=%s", comment.ID, comment.PostID)
		return
	}

	spam, reason, err := s.checkCommentSpam(context.Background(), comment, *post)
	if err != nil {
		failure := spamCheckFailureReason(err)
		if updateErr := s.store.UpdateCommentStatus(ctx, comment.ID, "approved", &failure); updateErr != nil {
			log.Printf("tasks: spam-recheck update failed comment_id=%s err=%v", comment.ID, updateErr)
		}
		return
	}

	status := "approved"
	var storedReason *string
	if spam {
		status = "rejected"
		if strings.TrimSpace(reason) == "" {
			reason = "flagged as spam"
		}
		storedReason = &reason
	}
	if updateErr := s.store.UpdateCommentStatus(ctx, comment.ID, status, storedReason); updateErr != nil {
		log.Printf("tasks: spam-recheck update failed comment_id=%s err=%v", comment.ID, updateErr)
		return
	}
	log.Printf("ai spam-recheck comment_id=%s status=%s", comment.ID, status)
}

// ---------------------------------------------------------------------------
// Generate meta description
// ---------------------------------------------------------------------------

func (s *service) processGenerateDescription(ctx context.Context, task *Task) error {
	var payload struct {
		PostID string `json:"post_id"`
	}
	if err := json.Unmarshal([]byte(task.Payload), &payload); err != nil {
		return fmt.Errorf("invalid payload: %w", err)
	}

	post, err := s.store.GetPostByID(ctx, payload.PostID)
	if err != nil {
		return fmt.Errorf("load post: %w", err)
	}
	if post == nil {
		return nil // post deleted, nothing to do
	}

	// Skip if description was set between queueing and processing.
	if strings.TrimSpace(post.MetaDescription) != "" {
		return nil
	}

	settings, err := s.store.GetAISettings(ctx)
	if err != nil {
		return fmt.Errorf("load ai settings: %w", err)
	}
	provider := dumbAISettings(settings)
	if provider == nil {
		return nil // AI not configured, skip silently
	}

	client, err := newLLMClient(*provider, false)
	if err != nil {
		return fmt.Errorf("create ai client: %w", err)
	}

	prompt := buildDescriptionPrompt(post.Title, post.ContentMarkdown)
	aiCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	log.Printf("ai description start post_id=%s provider=%s model=%s",
		post.ID,
		strings.ToLower(strings.TrimSpace(provider.Provider)),
		strings.TrimSpace(provider.Model),
	)
	start := time.Now()
	resp, err := client.Generate(aiCtx, prompt)
	if err != nil {
		log.Printf("ai description failed post_id=%s dt=%s err=%v", post.ID, time.Since(start), err)
		return fmt.Errorf("ai generation: %w", err)
	}
	log.Printf("ai description done post_id=%s dt=%s", post.ID, time.Since(start))

	description := parseDescriptionResponse(resp.Text())
	if description == "" {
		return fmt.Errorf("ai returned empty description")
	}

	if err := s.updatePostDescription(ctx, post.ID, description); err != nil {
		return fmt.Errorf("update post: %w", err)
	}
	return nil
}

func (s *service) updatePostDescription(ctx context.Context, postID, description string) error {
	description = strings.TrimSpace(description)
	if postID == "" || description == "" {
		return nil
	}

	latest, err := s.store.GetPostByID(ctx, postID)
	if err != nil {
		return err
	}
	if latest == nil {
		return nil
	}

	// Respect edits made while the AI request was running.
	if strings.TrimSpace(latest.MetaDescription) != "" {
		return nil
	}

	latest.MetaDescription = description
	return s.store.UpdatePost(ctx, latest)
}

func buildDescriptionPrompt(title, content string) []*llmhub.Message {
	excerpt := markdownToPlainText(content)
	excerpt = trimToLength(excerpt, 3000)

	system := llmhub.NewSystemMessage(llmhub.Text(
		`You are an expert SEO copywriter who creates irresistible meta descriptions that maximize click-through rates from search results.

Create a meta description for this blog post following these rules:
- 140-160 characters maximum
- Open with a bold claim, surprising fact, provocative question, or counterintuitive insight
- Make the reader feel they'll miss out if they don't click
- Include a clear benefit or takeaway
- Use power words that trigger emotion (discover, proven, secret, essential, mistake, etc.)
- Write in second person ("you") when appropriate
- Avoid weak openings like "This post discusses...", "In this article...", "Learn about..."
- Do NOT repeat the title verbatim
- Return ONLY the description text, nothing else — no quotes, no JSON, no labels`,
	))
	user := llmhub.NewUserMessage(llmhub.Text(
		"Title: " + title + "\n\nContent:\n" + excerpt,
	))
	return []*llmhub.Message{system, user}
}

func parseDescriptionResponse(text string) string {
	trimmed := stripThinkTags(text)
	if trimmed == "" {
		return ""
	}

	// Try to parse as JSON in case the model wraps it.
	var obj map[string]string
	if json.Unmarshal([]byte(trimmed), &obj) == nil {
		for _, key := range []string{"meta_description", "description", "text"} {
			if v, ok := obj[key]; ok && strings.TrimSpace(v) != "" {
				trimmed = strings.TrimSpace(v)
				break
			}
		}
	}

	// Strip surrounding quotes.
	if len(trimmed) >= 2 {
		if (trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"') ||
			(trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'') {
			trimmed = trimmed[1 : len(trimmed)-1]
		}
	}

	// Truncate to 160 chars if needed.
	runes := []rune(trimmed)
	if len(runes) > 160 {
		trimmed = string(runes[:157]) + "..."
	}

	return trimmed
}

// ---------------------------------------------------------------------------
// Generate tags (async task)
// ---------------------------------------------------------------------------

func (s *service) processGenerateTags(ctx context.Context, task *Task) error {
	var payload struct {
		PostID string `json:"post_id"`
	}
	if err := json.Unmarshal([]byte(task.Payload), &payload); err != nil {
		return fmt.Errorf("invalid payload: %w", err)
	}

	post, err := s.store.GetPostByID(ctx, payload.PostID)
	if err != nil {
		return fmt.Errorf("load post: %w", err)
	}
	if post == nil {
		return nil
	}

	// Skip if tags were already set.
	tags, err := s.store.GetPostTags(ctx, post.ID)
	if err != nil {
		return fmt.Errorf("load tags: %w", err)
	}
	if len(tags) > 0 {
		return nil
	}

	settings, err := s.store.GetAISettings(ctx)
	if err != nil {
		return fmt.Errorf("load ai settings: %w", err)
	}
	provider := dumbAISettings(settings)
	if provider == nil {
		return nil
	}

	client, err := newLLMClient(*provider, false)
	if err != nil {
		return fmt.Errorf("create ai client: %w", err)
	}

	prompt := buildTaggingPrompt(post.Title, post.ContentMarkdown)
	aiCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	log.Printf("ai tagger-task start post_id=%s provider=%s model=%s",
		post.ID,
		strings.ToLower(strings.TrimSpace(provider.Provider)),
		strings.TrimSpace(provider.Model),
	)
	start := time.Now()
	resp, err := client.Generate(aiCtx, prompt)
	if err != nil {
		log.Printf("ai tagger-task failed post_id=%s dt=%s err=%v", post.ID, time.Since(start), err)
		return fmt.Errorf("ai generation: %w", err)
	}
	log.Printf("ai tagger-task done post_id=%s dt=%s", post.ID, time.Since(start))

	resultTags := parseTaggingResponse(resp.Text())
	if len(resultTags) == 0 {
		return fmt.Errorf("ai returned no tags")
	}

	return s.store.SetPostTags(ctx, post.ID, resultTags)
}

// ---------------------------------------------------------------------------
// Import images
// ---------------------------------------------------------------------------

type importImagesPayload struct {
	BaseSiteURL string   `json:"base_site_url"`
	PostIDs     []string `json:"post_ids"`
}

type importImagesResult struct {
	URLMap         map[string]string `json:"url_map"`
	ProcessedCount int               `json:"processed_count"`
	TotalCount     int               `json:"total_count"`
	Errors         []string          `json:"errors,omitempty"`
	ReplacedCount  int               `json:"replaced_count"`
}

func (s *service) processImportImages(ctx context.Context, task *Task) error {
	if s.cfg.ImageStore == nil {
		return fmt.Errorf("image store not configured")
	}

	var payload importImagesPayload
	if err := json.Unmarshal([]byte(task.Payload), &payload); err != nil {
		return fmt.Errorf("invalid payload: %w", err)
	}
	if payload.BaseSiteURL == "" {
		return fmt.Errorf("base_site_url is required")
	}

	// Restore progress from previous run (for resumability).
	var result importImagesResult
	if task.Result != "" && task.Result != "{}" {
		_ = json.Unmarshal([]byte(task.Result), &result)
	}
	if result.URLMap == nil {
		result.URLMap = map[string]string{}
	}

	// Gather unique image URLs from all imported posts.
	resolvedImages := map[string][]string{}
	for _, postID := range payload.PostIDs {
		post, err := s.store.GetPostByID(ctx, postID)
		if err != nil || post == nil {
			continue
		}
		for _, candidate := range extractImageCandidates(post.ContentHTML, post.ContentMarkdown, payload.BaseSiteURL) {
			aliases := resolvedImages[candidate.Resolved]
			aliases = appendImageAlias(aliases, candidate.Raw)
			aliases = appendImageAlias(aliases, candidate.Resolved)
			resolvedImages[candidate.Resolved] = aliases
		}
	}

	result.TotalCount = len(resolvedImages)
	log.Printf("tasks: image import found %d unique images from %d posts", result.TotalCount, len(payload.PostIDs))

	// Download each image, skipping already-processed ones.
	for resolvedURL, aliases := range resolvedImages {
		if _, ok := result.URLMap[resolvedURL]; ok {
			continue // already downloaded in a previous run
		}

		newURL, err := s.downloadAndStoreImage(ctx, resolvedURL)
		if err != nil {
			log.Printf("tasks: image download failed url=%s err=%v", resolvedURL, err)
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", resolvedURL, err))
			result.ProcessedCount++
			s.saveTaskResult(ctx, task, result)
			continue
		}

		log.Printf("tasks: image downloaded url=%s -> %s", resolvedURL, newURL)
		result.URLMap[resolvedURL] = newURL
		for _, alias := range aliases {
			result.URLMap[alias] = newURL
		}
		result.ProcessedCount++
		s.saveTaskResult(ctx, task, result)
	}

	// Replace old URLs with new URLs in all imported posts.
	for _, postID := range payload.PostIDs {
		post, err := s.store.GetPostByID(ctx, postID)
		if err != nil || post == nil {
			continue
		}

		changed := false
		for oldURL, newURL := range result.URLMap {
			if strings.Contains(post.ContentMarkdown, oldURL) {
				post.ContentMarkdown = strings.ReplaceAll(post.ContentMarkdown, oldURL, newURL)
				changed = true
			}
			if strings.Contains(post.ContentHTML, oldURL) {
				post.ContentHTML = strings.ReplaceAll(post.ContentHTML, oldURL, newURL)
				changed = true
			}
		}

		if changed {
			if err := s.store.UpdatePost(ctx, post); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("update post %s: %v", postID, err))
			} else {
				result.ReplacedCount++
			}
		}
	}

	s.saveTaskResult(ctx, task, result)
	log.Printf("tasks: image import complete downloaded=%d replaced=%d errors=%d",
		len(result.URLMap), result.ReplacedCount, len(result.Errors))
	return nil
}

func (s *service) downloadAndStoreImage(ctx context.Context, imageURL string) (string, error) {
	client := &http.Client{Timeout: 60 * time.Second}
	req, err := http.NewRequestWithContext(ctx, "GET", imageURL, nil)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("http status %d", resp.StatusCode)
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" || !strings.HasPrefix(contentType, "image/") {
		// Guess from the URL extension.
		contentType = contentTypeFromExtension(path.Ext(imageURL))
	}

	// Extract filename from URL path.
	parsedURL, _ := url.Parse(imageURL)
	filename := path.Base(parsedURL.Path)
	if filename == "" || filename == "." || filename == "/" {
		filename = "image" + extensionFromContentType(contentType)
	}

	// Deterministic ID from URL so the same image is not duplicated.
	id := imageURLHash(imageURL)

	// Limit to 50 MB.
	limited := io.LimitReader(resp.Body, 50<<20)

	savedURL, err := s.cfg.ImageStore.SaveImage(ctx, id, filename, contentType, limited)
	if err != nil {
		return "", fmt.Errorf("store: %w", err)
	}

	// Build the public-facing URL using the blog's own route prefix
	// rather than relying on the image store's URLPrefix, which may
	// point at the admin path.
	savedFilename := path.Base(savedURL)
	newURL := s.routePrefix + "/images/" + savedFilename
	return newURL, nil
}

// imageURLHash returns a deterministic hex ID for a given URL.
func imageURLHash(imageURL string) string {
	sum := sha256.Sum256([]byte(imageURL))
	return hex.EncodeToString(sum[:16])
}

type imageCandidate struct {
	Raw      string
	Resolved string
}

// extractImageCandidates finds image URLs in HTML/Markdown content from the given base site.
func extractImageCandidates(html, markdown, baseSiteURL string) []imageCandidate {
	baseSiteURL = strings.TrimSpace(baseSiteURL)
	if baseSiteURL != "" && !strings.HasSuffix(baseSiteURL, "/") {
		baseSiteURL += "/"
	}
	parsedBase, err := url.Parse(baseSiteURL)
	if err != nil || parsedBase.Host == "" {
		return nil
	}
	baseHost := parsedBase.Host
	fullText := html + "\n" + markdown

	var candidates []string
	if matches := imageURLRe.FindAllString(fullText, -1); len(matches) > 0 {
		candidates = append(candidates, matches...)
	}
	if matches := htmlImageSrcRe.FindAllStringSubmatch(fullText, -1); len(matches) > 0 {
		for _, match := range matches {
			if len(match) > 1 {
				candidates = append(candidates, match[1])
			}
		}
	}
	if matches := markdownImageURLRe.FindAllStringSubmatch(fullText, -1); len(matches) > 0 {
		for _, match := range matches {
			if len(match) > 1 {
				candidates = append(candidates, match[1])
			}
		}
	}

	seen := map[string]bool{}
	var result []imageCandidate
	for _, raw := range candidates {
		cleaned, resolved, ok := resolveImageURL(raw, parsedBase, baseHost)
		if !ok {
			continue
		}
		if seen[resolved] {
			continue
		}
		seen[resolved] = true
		result = append(result, imageCandidate{Raw: cleaned, Resolved: resolved})
	}
	return result
}

func resolveImageURL(raw string, base *url.URL, baseHost string) (string, string, bool) {
	if base == nil {
		return "", "", false
	}
	clean := strings.TrimSpace(strings.TrimRight(raw, ".,;:!?\"')"))
	if clean == "" {
		return "", "", false
	}
	parsed, err := url.Parse(clean)
	if err != nil {
		return "", "", false
	}
	if parsed.Scheme == "" && strings.HasPrefix(clean, "//") {
		parsed.Scheme = base.Scheme
	}
	if parsed.Host == "" {
		parsed = base.ResolveReference(parsed)
	}
	if parsed.Host != baseHost {
		return "", "", false
	}
	if !hasImageExtension(parsed.Path) {
		return "", "", false
	}
	return clean, parsed.String(), true
}

func appendImageAlias(aliases []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return aliases
	}
	for _, existing := range aliases {
		if existing == value {
			return aliases
		}
	}
	return append(aliases, value)
}

func hasImageExtension(pathValue string) bool {
	switch strings.ToLower(path.Ext(pathValue)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".svg", ".bmp", ".ico":
		return true
	default:
		return false
	}
}

var imageURLRe = regexp.MustCompile(`https?://[^\s"'<>\)]+\.(?:jpg|jpeg|png|gif|webp|svg|bmp|ico)(?:\?[^\s"'<>\)]*)?`)
var htmlImageSrcRe = regexp.MustCompile(`(?i)src=["']([^"']+)["']`)
var markdownImageURLRe = regexp.MustCompile(`!\[[^\]]*\]\(([^\)]+)\)`)

// saveTaskResult persists intermediate progress for resumability.
func (s *service) saveTaskResult(ctx context.Context, task *Task, result any) {
	data, err := json.Marshal(result)
	if err != nil {
		return
	}
	task.Result = string(data)
	task.UpdatedAt = time.Now().UTC()
	_ = s.store.UpdateTask(ctx, task)
}
