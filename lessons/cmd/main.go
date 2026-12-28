package main

import (
 "context"
 "fmt"
 "log/slog"
 "net/http"
 "os"
 "os/signal"
 "syscall"
 "sync"
 "strings"
 "time"
 _ "time/tzdata"

 "github.com/Quantum103/Tele_arch/lessons/internal/bibletext"
 "github.com/Quantum103/Tele_arch/lessons/internal/clients"
 "github.com/Quantum103/Tele_arch/lessons/internal/config"
 "github.com/Quantum103/Tele_arch/lessons/internal/database"
 "github.com/Quantum103/Tele_arch/lessons/internal/handlers"
 "github.com/Quantum103/Tele_arch/lessons/internal/middleware"
 repository "github.com/Quantum103/Tele_arch/lessons/internal/repo"
 "github.com/Quantum103/Tele_arch/lessons/internal/service"
 "github.com/Quantum103/Tele_arch/shared/pkg/servicehttp"
)

func main(){
 if err:=run();err!=nil{slog.Error("Lessons Service stopped","error",err);os.Exit(1)}
}
func run()error{
 logger:=slog.New(slog.NewJSONHandler(os.Stdout,nil))
 cfg,err:=config.Load();if err!=nil{return fmt.Errorf("load Lessons configuration: %w",err)}
 ctx,cancel:=signal.NotifyContext(context.Background(),os.Interrupt,syscall.SIGTERM);defer cancel()

 runtimePool,err:=database.OpenPool(ctx,cfg.DatabaseURL,20,"lessons_runtime",false);if err!=nil{return fmt.Errorf("connect runtime PostgreSQL: %w",err)};defer runtimePool.Close()
 systemPool,err:=database.OpenPool(ctx,cfg.SystemDatabaseURL,8,"lessons_system",true);if err!=nil{return fmt.Errorf("connect system PostgreSQL: %w",err)};defer systemPool.Close()

 httpClient:=&http.Client{Timeout:5*time.Second}
 authClient,userClient,err:=clients.New(clients.Config{
  AuthBaseURL:cfg.AuthServiceURL,UserBaseURL:cfg.UserServiceURL,
  AuthServiceToken:cfg.AuthServiceToken,UserServiceToken:cfg.UserServiceToken,HTTPClient:httpClient,
 })
 if err!=nil{return fmt.Errorf("configure Auth/User Service clients: %w",err)}
 notificationClient,err:=clients.NewNotificationClient(cfg.NotificationsServiceURL,cfg.UserServiceToken,httpClient)
 if err!=nil{return fmt.Errorf("configure Notifications Service client: %w",err)}

 catalogRepo:=repository.NewCatalogRepositoryWithPools(runtimePool,systemPool)
 contentRepo:=repository.NewContentRepository(runtimePool)
 enrollmentRepo:=repository.NewEnrollmentRepositoryWithPools(runtimePool,systemPool)
 enrollmentRepo.SetCompletionNotifier(notificationClient)
 courseEnrollmentRepo:=repository.NewCourseEnrollmentRepositoryWithUserService(runtimePool,systemPool,userClient)
 answerRepo:=repository.NewAnswerRepositoryWithPools(runtimePool,systemPool)
 curatorRepo:=repository.NewCuratorLearningRepositoryWithUserService(systemPool,userClient)
 bibleRepo:=repository.NewBibleChapterRepository(runtimePool)
 dashboardRepo:=repository.NewDashboardStatisticsRepository(systemPool)

 catalogService:=service.NewCatalogService(catalogRepo,contentRepo)
 authoringService:=service.NewAuthoringService(catalogRepo)
 learningService:=service.NewLearningService(userClient,catalogRepo,contentRepo,enrollmentRepo,answerRepo,courseEnrollmentRepo)
 curatorLearningService:=service.NewCuratorLearningService(curatorRepo)
 dashboardService:=service.NewDashboardStatisticsService(userClient,dashboardRepo)
 cabinetService:=service.NewStudentCabinetService(userClient,courseEnrollmentRepo)
 externalBibleClient:=&http.Client{Timeout:12*time.Second}
 bibleService:=service.NewBibleChapterService(
  bibleRepo,bibletext.NewMidvashClient(externalBibleClient),
  bibletext.NewGetBibleClient(externalBibleClient),logger,
 )

 readinessChecker:=database.NewReadinessChecker(runtimePool)
 handler,err:=handlers.NewHandler(handlers.Dependencies{
  Auth:authClient,Users:userClient,Catalog:catalogService,Authoring:authoringService,
  CourseLearning:curatorLearningService,Dashboard:dashboardService,
  Cabinet:cabinetService,Learning:learningService,Bible:bibleService,
  PublicOrigin:cfg.PublicOrigin,InternalServiceTokens:cfg.InternalServiceTokens,
  Logger:logger,Database:readinessChecker,Notifications:notificationClient,
 })
 if err!=nil{return fmt.Errorf("build Lessons HTTP API: %w",err)}
 workerCtx,workerCancel:=context.WithCancel(ctx)
 var workerWG sync.WaitGroup
 if strings.TrimSpace(cfg.TelegraphAccessToken)!="" {
  telegraphClient,clientErr:=service.NewTelegraphAPIClient(cfg.TelegraphAccessToken,cfg.TelegraphAuthorName,&http.Client{Timeout:20*time.Second})
  if clientErr!=nil { workerCancel(); return fmt.Errorf("configure Telegraph publisher: %w",clientErr) }
  telegraphWorker,workerErr:=service.NewTelegraphPublishingWorker(bibleRepo,bibleService,telegraphClient,logger)
  if workerErr!=nil { workerCancel(); return fmt.Errorf("configure Telegraph worker: %w",workerErr) }
  for workerIndex:=0;workerIndex<2;workerIndex++ {
   workerWG.Add(1)
   go func(index int) {
    defer workerWG.Done()
    if err:=telegraphWorker.Run(workerCtx,readinessChecker.CheckReady);err!=nil&&workerCtx.Err()==nil {
     logger.Error("Telegraph publishing worker stopped","worker",index,"error",err)
    }
   }(workerIndex+1)
  }
  logger.Info("Telegraph publishing workers enabled","workers",2)
 } else {
  logger.Info("Telegraph publishing workers disabled","reason","LESSONS_TELEGRAPH_ACCESS_TOKEN is not configured")
 }
 logger.Info("Lessons Service listening","address",cfg.HTTPAddr)
 runErr:=servicehttp.Run(ctx,cfg.HTTPAddr,middleware.SecurityHeaders(handler))
 workerCancel()
 workerWG.Wait()
 return runErr
}
