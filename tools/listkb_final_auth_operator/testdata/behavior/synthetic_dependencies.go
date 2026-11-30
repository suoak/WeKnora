package main
import("context";"errors")
type StringArray []string
type APIKeyScopeType string
type DocumentOperation string
const DocumentRead DocumentOperation="read"
const DocumentSearch DocumentOperation="search"
var ErrForbidden=errors.New("forbidden")
var ErrUnauthorized=errors.New("unauthorized")
var ErrOwnershipForbidden=errors.New("ownership forbidden")
var ErrNotFound=errors.New("not found")
var ErrLegacySourceRestricted=errors.New("source restricted")
type Principal struct{ID string}
type Caller struct{UserID string}
type TenantAPIKeyScope struct{KeyID uint64}
type fixtureKey int
const(PrincipalContextKey fixtureKey=iota;callerKey;credentialKey;testFixtureKey)
func CallerFromContext(ctx context.Context) Caller { v,_:=ctx.Value(callerKey).(Caller);return v }
func normalizedReadCredential(ctx context.Context)*TenantAPIKeyScope{v,_:=ctx.Value(credentialKey).(*TenantAPIKeyScope);return v}
type PortalKBDescriptor struct{TenantID uint64;ID string}
type PortalKBTarget struct{
 resolver *fakeResolver;principal Principal;caller Caller;credential *TenantAPIKeyScope
 public *EnterpriseReadGrant;descriptor PortalKBDescriptor
 privateSnapshot *EnterpriseReadSnapshot;reads,searches []*DocumentReadGrant
}
type fakeResolver struct{Enabled bool;Employees *employee;Public *EnterprisePublicReader;Documents *documents;Store any;PublishedDefaults bool}
type documents struct{base *baseCheck}
type employee struct{f *fixture}
func(e *employee)IsEnterpriseEmployee(ctx context.Context,id string)(bool,error){e.f.calls=append(e.f.calls,"employee");return e.f.employee,e.f.employeeErr}
type EnterpriseReadGrant struct{userID string;keyID uint64;kbID string;snapshot *EnterpriseReadSnapshot}
type EnterprisePublicReader struct{f *fixture}
func(r *EnterprisePublicReader)Authorize(ctx context.Context,kb string)(*EnterpriseReadGrant,error){
 r.f.calls=append(r.f.calls,"public.authorize")
 if r.f.authorizeErr!=nil{return nil,r.f.authorizeErr}
 user:=secretMarker;if r.f.identityMismatch{user+="-other"}
 return &EnterpriseReadGrant{userID:user,keyID:34,kbID:"synthetic-kb",snapshot:clonePortalSnapshot(r.f.publicFresh)},nil
}
type baseCheck struct{f *fixture}
func(b *baseCheck)CheckDocumentReadBase(ctx context.Context,tenant uint64,kb string,op DocumentOperation,public bool)error{
 label:="private.base.";if public{label="public.base."};label+=string(op)
 b.f.calls=append(b.f.calls,label)
 if op==DocumentRead{return b.f.baseReadErr};return b.f.baseSearchErr
}
func loadPortalDocumentSnapshot(ctx context.Context,store any,published bool,user string,key uint64,kb string)(*EnterpriseReadSnapshot,error){
 f:=store.(*fixture);f.calls=append(f.calls,"private.load");return clonePortalSnapshot(f.privateFresh),f.loadErr
}
func checkLiveDocumentCredential(s *EnterpriseReadSnapshot,user string,key uint64,explicit bool)error{
 activeFixture.calls=append(activeFixture.calls,"private.credential");return activeFixture.credentialErr
}
func(t *PortalKBTarget)privateContext(ctx context.Context)(context.Context,error){
 f:=ctx.Value(testFixtureKey).(*fixture);f.calls=append(f.calls,"private.context");return ctx,f.privateContextErr
}
type DocumentReadGrant struct{f *fixture}
func(g *DocumentReadGrant)Revalidate(ctx context.Context)error{
 g.f.grantCalls++;g.f.calls=append(g.f.calls,"document.grant")
 if g.f.grantCalls==g.f.grantFailAt{return opaqueErr};return nil
}
const secretMarker="SYNTHETIC_PRIVATE_VALUE_NEVER_IN_DIAGNOSTICS"
var errorStringCalls int
type privateError struct{}
func(*privateError)Error()string{errorStringCalls++;return secretMarker}
type databaseError struct{}
func(*databaseError)Error()string{errorStringCalls++;return secretMarker}
func(*databaseError)SQLState()string{return "25006"}
var opaqueErr error=&privateError{}
var dbErr error=&databaseError{}
type fixture struct{
 calls []string;employee bool;employeeErr,authorizeErr,baseReadErr,baseSearchErr,loadErr,credentialErr,privateContextErr error
 publicFresh,privateFresh *EnterpriseReadSnapshot;identityMismatch bool;grantCalls,grantFailAt int
}
var activeFixture *fixture
func syntheticSnapshot()*EnterpriseReadSnapshot{
 return &EnterpriseReadSnapshot{UserID:secretMarker,UserActive:true,TenantID:10000,TenantActive:true,
  KBID:"synthetic-kb",KBType:"document",PortalPublished:true,KB:EnterprisePolicy{Reason:secretMarker},
  Documents:[]EnterpriseDocumentState{{ID:secretMarker,TenantID:10000,KnowledgeBaseID:"synthetic-kb",CurrentVersion:"synthetic-v1"}}}
}
func makeFixture(name string)(*fixture,*PortalKBTarget,context.Context){
 f:=&fixture{employee:true,publicFresh:syntheticSnapshot(),privateFresh:syntheticSnapshot()}
 target:=&PortalKBTarget{principal:Principal{secretMarker},caller:Caller{secretMarker},credential:&TenantAPIKeyScope{34},
  public:&EnterpriseReadGrant{userID:secretMarker,keyID:34,kbID:"synthetic-kb",snapshot:syntheticSnapshot()},
  descriptor:PortalKBDescriptor{10000,"synthetic-kb"}}
 target.resolver=&fakeResolver{Enabled:true,Employees:&employee{f},Public:&EnterprisePublicReader{f},Documents:&documents{&baseCheck{f}},Store:f,PublishedDefaults:true}
 ctx:=context.WithValue(context.Background(),PrincipalContextKey,target.principal)
 ctx=context.WithValue(ctx,callerKey,target.caller);ctx=context.WithValue(ctx,credentialKey,target.credential);ctx=context.WithValue(ctx,testFixtureKey,f)
 switch name{
 case"TARGET_NIL":target=nil
 case"TARGET_DISABLED":target.resolver.Enabled=false
 case"CONTEXT_PRINCIPAL":ctx=context.WithValue(ctx,PrincipalContextKey,Principal{"other"})
 case"CONTEXT_CALLER":ctx=context.WithValue(ctx,callerKey,Caller{"other"})
 case"CONTEXT_CREDENTIAL":ctx=context.WithValue(ctx,credentialKey,&TenantAPIKeyScope{35})
 case"EMPLOYEE_ERROR":f.employeeErr=opaqueErr
 case"EMPLOYEE_FALSE":f.employee=false
 case"AUTHORIZE_OPAQUE":f.authorizeErr=opaqueErr
 case"AUTHORIZE_DATABASE":f.authorizeErr=dbErr
 case"AUTHORIZE_DEADLINE":f.authorizeErr=context.DeadlineExceeded
 case"AUTHORIZE_CANCELED":f.authorizeErr=context.Canceled
 case"AUTHORIZE_FORBIDDEN":f.authorizeErr=ErrForbidden
 case"AUTHORIZE_UNAUTHORIZED":f.authorizeErr=ErrUnauthorized
 case"AUTHORIZE_LEGACY":f.authorizeErr=ErrLegacySourceRestricted
 case"PUBLIC_IDENTITY":f.identityMismatch=true
 case"PUBLIC_ANNOTATION":f.publicFresh.KB.Reason=secretMarker+"-changed"
 case"PUBLIC_CONTENT_VERSION":f.publicFresh.Documents[0].CurrentVersion="synthetic-v2"
 case"PUBLIC_BASE_READ":f.baseReadErr=opaqueErr
 case"PUBLIC_BASE_SEARCH":f.baseSearchErr=opaqueErr
 }
 if len(name)>=8&&name[:8]=="PRIVATE_"{
  target.public=nil;target.privateSnapshot=syntheticSnapshot()
  switch name{
  case"PRIVATE_LOAD":f.loadErr=opaqueErr
  case"PRIVATE_SNAPSHOT":f.privateFresh.KB.Reason=secretMarker+"-changed"
  case"PRIVATE_CREDENTIAL":f.credentialErr=ErrUnauthorized
  case"PRIVATE_CONTEXT":f.privateContextErr=opaqueErr
  case"PRIVATE_BASE_READ":f.baseReadErr=opaqueErr
  case"PRIVATE_BASE_SEARCH":f.baseSearchErr=opaqueErr
  }
 }
 if len(name)>=6&&name[:6]=="GRANT_"{
  target.public=nil
  switch name{
  case"GRANT_EMPTY":
  case"GRANT_COUNT_MISMATCH":target.reads=[]*DocumentReadGrant{{f:f}}
  default:
   target.reads=[]*DocumentReadGrant{{f:f}};target.searches=[]*DocumentReadGrant{{f:f}}
   if name=="GRANT_CONTEXT"{f.privateContextErr=opaqueErr}
   if name=="GRANT_READ"{f.grantFailAt=1}
   if name=="GRANT_SEARCH"{f.grantFailAt=2}
  }
 }
 return f,target,ctx
}
