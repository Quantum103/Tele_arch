package handlers

import (
"errors"
 "net/http"
 "context"
 "github.com/Quantum103/Tele_arch/lessons/internal/clients"
 "github.com/Quantum103/Tele_arch/lessons/internal/rlscontext"
  "github.com/Quantum103/Tele_arch/lessons/internal/service"
 "strconv"
 "strings"
 "github.com/Quantum103/Tele_arch/lessons/internal/domain"
)

type botStudentRequest struct { TelegramID int64 `json:"telegram_id"`; Mode string `json:"mode"` }
type botAnswerRequest struct {
 TelegramID int64 `json:"telegram_id"`
 QuestionID int64 `json:"question_id"`
 AnswerText string `json:"answer_text"`
 SelectedOptionIDs []int64 `json:"selected_option_ids"`
 IdempotencyKey string `json:"idempotency_key"`
}
type botNavigateRequest struct { TelegramID int64 `json:"telegram_id"`; Direction string `json:"direction"` }
func(h *handlers)botRoutes()http.Handler {
 mux:=http.NewServeMux()
 mux.HandleFunc("GET /internal/v1/lessons-bot/bible/books/{bookID}/chapters/{chapterNumber}",h.botBibleChapter)
 mux.HandleFunc("GET /internal/v1/lessons-bot/courses",func(w http.ResponseWriter,r *http.Request){items,err:=h.catalog.ListCourses(r.Context());if err!=nil{h.writeAPIError(w,err,"получить каталог для Lessons Bot");return};if items==nil{items=[]domain.Course{}};writeJSON(w,http.StatusOK,map[string]any{"courses":items})})
 mux.HandleFunc("POST /internal/v1/lessons-bot/courses/{courseID}/start",h.botStartCourse)
 mux.HandleFunc("GET /internal/v1/lessons-bot/course-runs/{runID}/lessons",h.botCourseLessons)
 mux.HandleFunc("POST /internal/v1/lessons-bot/course-runs/{runID}/lessons/{lessonID}/start",h.botStartLesson)
 mux.HandleFunc("GET /internal/v1/lessons-bot/lesson-enrollments/{enrollmentID}/progress",h.botProgress)
 mux.HandleFunc("GET /internal/v1/lessons-bot/lesson-enrollments/{enrollmentID}/questions",h.botQuestions)
 mux.HandleFunc("POST /internal/v1/lessons-bot/lesson-enrollments/{enrollmentID}/answers",h.botSubmitAnswer)
 mux.HandleFunc("POST /internal/v1/lessons-bot/lesson-enrollments/{enrollmentID}/navigate",h.botNavigate)
 mux.HandleFunc("POST /internal/v1/lessons-bot/lesson-enrollments/{enrollmentID}/complete",h.botComplete)
 return mux
}
func(h *handlers)botStudent(r *http.Request,telegramID int64)(domain.Student,error){
 if telegramID<=0{return domain.Student{},domain.ErrInvalidInput}
 s,err:=h.users.GetByTelegramID(r.Context(),telegramID);if err!=nil{return domain.Student{},err}
 if s.ID<=0||s.AccountStatus!="active"{return domain.Student{},domain.ErrInvalidState}
 if strings.TrimSpace(s.RLSContextToken)=="" { return domain.Student{}, clients.ErrDependencyUnavailable }
 return s,nil
}

func botStudentContext(ctx context.Context, student domain.Student) context.Context {
	return rlscontext.WithToken(ctx, student.RLSContextToken)
}
func(h *handlers)botStartCourse(w http.ResponseWriter,r *http.Request){
 courseID,ok:=parsePositiveID(w,r.PathValue("courseID"));if !ok{return}
 var input botStudentRequest;if err:=decodeJSONBodyWithLimit(w,r,&input,16<<10);err!=nil{writeInvalidAdminRequest(w,err);return}
 s,err:=h.botStudent(r,input.TelegramID);if err!=nil{writeMiniAppDomainError(w,err);return}
 ctx:=botStudentContext(r.Context(),s)
 if input.Mode!="ai"&&input.Mode!="curator"{writeJSON(w,http.StatusBadRequest,apiErrorResponse{Error:"invalid_learning_mode"});return}
 p,err:=h.mini.deps.Learning.StartCourse(ctx,s.ID,courseID,input.Mode);if err!=nil{writeMiniAppDomainError(w,err);return};writeJSON(w,http.StatusOK,p)
}
func(h *handlers)botCourseLessons(w http.ResponseWriter,r *http.Request){
 runID,ok:=parsePositiveID(w,r.PathValue("runID"));if !ok{return}
 telegramID,_:=strconv.ParseInt(r.URL.Query().Get("telegram_id"),10,64);s,err:=h.botStudent(r,telegramID);if err!=nil{writeMiniAppDomainError(w,err);return}
 ctx:=botStudentContext(r.Context(),s)
 items,err:=h.mini.deps.Learning.CourseLessons(ctx,s.ID,runID);if err!=nil{writeMiniAppDomainError(w,err);return};if items==nil{items=[]domain.CourseEnrollmentLesson{}}
 writeJSON(w,http.StatusOK,map[string]any{"lessons":items})
}
func(h *handlers)botStartLesson(w http.ResponseWriter,r *http.Request){
 runID,ok:=parsePositiveID(w,r.PathValue("runID"));if !ok{return};lessonID,ok:=parsePositiveID(w,r.PathValue("lessonID"));if !ok{return}
 telegramID,_:=strconv.ParseInt(r.URL.Query().Get("telegram_id"),10,64);s,err:=h.botStudent(r,telegramID);if err!=nil{writeMiniAppDomainError(w,err);return}
 ctx:=botStudentContext(r.Context(),s)
 active,err:=h.mini.deps.Learning.ActiveCourse(ctx,s.ID);if err!=nil{writeMiniAppDomainError(w,err);return}
 if active.Enrollment.ID!=runID||active.Enrollment.Status!="in_progress"{writeMiniAppDomainError(w,domain.ErrInvalidState);return}
 p,err:=h.mini.deps.Learning.StartLessonForCourse(ctx,s.ID,runID,active.Enrollment.CourseID,lessonID);if err!=nil{writeMiniAppDomainError(w,err);return}
 state,err:=h.mini.deps.Learning.ListLessonQuestions(ctx,s.ID,p.Enrollment.ID);if err!=nil{writeMiniAppDomainError(w,err);return}
 out:=miniAppLessonQuestionsResponse{Progress:state.Progress,LessonDescription:state.LessonDescription,Questions:[]miniAppQuestion{},AtEnd:len(state.Questions)==0}
 for _,q:=range state.Questions{out.Questions=append(out.Questions,miniAppQuestionFromState(q))};writeJSON(w,http.StatusOK,out)
}
func(h *handlers)botProgress(w http.ResponseWriter,r *http.Request){
 id,ok:=parsePositiveID(w,r.PathValue("enrollmentID"));if !ok{return};telegramID,_:=strconv.ParseInt(r.URL.Query().Get("telegram_id"),10,64);s,err:=h.botStudent(r,telegramID);if err!=nil{writeMiniAppDomainError(w,err);return}
 ctx:=botStudentContext(r.Context(),s)
 p,err:=h.mini.deps.Learning.GetProgress(ctx,s.ID,id);if err!=nil{writeMiniAppDomainError(w,err);return};writeJSON(w,http.StatusOK,p)
}
func(h *handlers)botQuestions(w http.ResponseWriter,r *http.Request){
 id,ok:=parsePositiveID(w,r.PathValue("enrollmentID"));if !ok{return};telegramID,_:=strconv.ParseInt(r.URL.Query().Get("telegram_id"),10,64);s,err:=h.botStudent(r,telegramID);if err!=nil{writeMiniAppDomainError(w,err);return}
 ctx:=botStudentContext(r.Context(),s)
 state,err:=h.mini.deps.Learning.ListLessonQuestions(ctx,s.ID,id);if err!=nil{writeMiniAppDomainError(w,err);return}
 out:=miniAppLessonQuestionsResponse{Progress:state.Progress,LessonDescription:state.LessonDescription,Questions:[]miniAppQuestion{},AtEnd:len(state.Questions)==0};for _,q:=range state.Questions{out.Questions=append(out.Questions,miniAppQuestionFromState(q))};writeJSON(w,http.StatusOK,out)
}
func(h *handlers)botSubmitAnswer(w http.ResponseWriter,r *http.Request){
 id,ok:=parsePositiveID(w,r.PathValue("enrollmentID"));if !ok{return};var in botAnswerRequest;if err:=decodeJSONBodyWithLimit(w,r,&in,16<<10);err!=nil{writeInvalidAdminRequest(w,err);return}
 s,err:=h.botStudent(r,in.TelegramID);if err!=nil{writeMiniAppDomainError(w,err);return}
 ctx:=botStudentContext(r.Context(),s)
 if in.QuestionID<=0||strings.TrimSpace(in.IdempotencyKey)==""{writeJSON(w,http.StatusBadRequest,apiErrorResponse{Error:"invalid_answer"});return}
 _,err=h.mini.deps.Learning.SubmitAnswer(ctx,domain.AnswerSubmission{StudentID:s.ID,EnrollmentID:id,QuestionID:in.QuestionID,AnswerText:in.AnswerText,SelectedOptionIDs:in.SelectedOptionIDs,IdempotencyKey:in.IdempotencyKey})
 if err!=nil{writeMiniAppDomainError(w,err);return};state,err:=h.mini.deps.Learning.OpenQuestion(ctx,s.ID,id,in.QuestionID);if err!=nil{writeMiniAppDomainError(w,err);return};writeJSON(w,http.StatusOK,miniAppStateResponse(state,false))
}
func(h *handlers)botNavigate(w http.ResponseWriter,r *http.Request){
 id,ok:=parsePositiveID(w,r.PathValue("enrollmentID"));if !ok{return};var in botNavigateRequest;if err:=decodeJSONBodyWithLimit(w,r,&in,16<<10);err!=nil{writeInvalidAdminRequest(w,err);return}
 s,err:=h.botStudent(r,in.TelegramID);if err!=nil{writeMiniAppDomainError(w,err);return}
 ctx:=botStudentContext(r.Context(),s)
 var state service.NavigationState
 switch in.Direction{case "next":state,err=h.mini.deps.Learning.NextQuestion(ctx,s.ID,id);case "previous":state,err=h.mini.deps.Learning.PreviousQuestion(ctx,s.ID,id);default:writeJSON(w,http.StatusBadRequest,apiErrorResponse{Error:"invalid_direction"});return}
 if errors.Is(err,domain.ErrNoNextQuestion){p,e:=h.mini.deps.Learning.GetProgress(ctx,s.ID,id);if e!=nil{writeMiniAppDomainError(w,e);return};writeJSON(w,http.StatusOK,miniAppQuestionResponse{Progress:p,AtEnd:true});return}
 if errors.Is(err,domain.ErrNoPreviousQuestion){p,e:=h.mini.deps.Learning.GetProgress(ctx,s.ID,id);if e!=nil||p.Enrollment.CurrentQuestionID==nil{writeMiniAppDomainError(w,domain.ErrInvalidState);return};state,err=h.mini.deps.Learning.OpenQuestion(ctx,s.ID,id,*p.Enrollment.CurrentQuestionID)}
 if err!=nil{writeMiniAppDomainError(w,err);return};writeJSON(w,http.StatusOK,miniAppStateResponse(state,false))
}
func(h *handlers)botComplete(w http.ResponseWriter,r *http.Request){
 id,ok:=parsePositiveID(w,r.PathValue("enrollmentID"));if !ok{return};var in botStudentRequest;if err:=decodeJSONBodyWithLimit(w,r,&in,16<<10);err!=nil{writeInvalidAdminRequest(w,err);return}
 s,err:=h.botStudent(r,in.TelegramID);if err!=nil{writeMiniAppDomainError(w,err);return}
 ctx:=botStudentContext(r.Context(),s)
 e,err:=h.mini.deps.Learning.CompleteLesson(ctx,s.ID,id);if err!=nil{writeMiniAppDomainError(w,err);return};writeJSON(w,http.StatusOK,miniAppCompleteResponse{Enrollment:e})
}

func(h *handlers)botBibleChapter(w http.ResponseWriter,r *http.Request){
 bookID,ok:=parsePositiveID(w,r.PathValue("bookID"));if !ok{return}
 chapter,ok:=parsePositiveID(w,r.PathValue("chapterNumber"));if !ok{return}
 result,err:=h.bible.GetChapter(r.Context(),int(bookID),int(chapter));if err!=nil{writeMiniAppDomainError(w,err);return}
 writeJSON(w,http.StatusOK,result)
}
