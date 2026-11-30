package main
import("context";"encoding/json";"reflect";"strings";"testing")
var cases=[]string{"PUBLIC_ALLOW","TARGET_NIL","TARGET_DISABLED","CONTEXT_PRINCIPAL","CONTEXT_CALLER","CONTEXT_CREDENTIAL",
 "EMPLOYEE_ERROR","EMPLOYEE_FALSE","AUTHORIZE_OPAQUE","AUTHORIZE_DATABASE","AUTHORIZE_DEADLINE","AUTHORIZE_CANCELED",
 "AUTHORIZE_FORBIDDEN","AUTHORIZE_UNAUTHORIZED","AUTHORIZE_LEGACY","PUBLIC_IDENTITY","PUBLIC_ANNOTATION",
 "PUBLIC_CONTENT_VERSION","PUBLIC_BASE_READ","PUBLIC_BASE_SEARCH","PRIVATE_ALLOW","PRIVATE_LOAD","PRIVATE_SNAPSHOT",
 "PRIVATE_CREDENTIAL","PRIVATE_CONTEXT","PRIVATE_BASE_READ","PRIVATE_BASE_SEARCH","GRANT_EMPTY","GRANT_COUNT_MISMATCH",
 "GRANT_ALLOW","GRANT_CONTEXT","GRANT_READ","GRANT_SEARCH"}
func TestOriginalOverlaySameOutcomeAndCalls(t *testing.T){
 for _,name:=range cases{for _,observed:=range []bool{false,true}{t.Run(name+map[bool]string{false:"_NO_SINK",true:"_CTX_SINK"}[observed],func(t *testing.T){
  before,old,oldctx:=makeFixture(name);activeFixture=before;errorStringCalls=0
  oldErr:=old.RevalidateOriginal(oldctx)
  after,target,ctx:=makeFixture(name);activeFixture=after
  var sink *Phase3FinalAuthDiagnostics
  if observed{ctx,sink=WithPhase3FinalAuthDiagnostics(ctx)}
  newErr:=target.Revalidate(ctx)
  if oldErr!=newErr{t.Fatal("original error identity changed")}
  if !reflect.DeepEqual(before.calls,after.calls){t.Fatal("dependency call count or order changed")}
  if errorStringCalls!=0{t.Fatal("diagnostic called sensitive error.Error")}
  raw,err:=json.Marshal(sink.Snapshot());if err!=nil{t.Fatal("diagnostic serialization failed")}
  if strings.Contains(string(raw),secretMarker)||strings.Contains(string(raw),"synthetic-kb"){t.Fatal("sensitive fixture value escaped")}
  if observed&&sink.Snapshot()["TARGET_ENTER.NONE"]!=1{t.Fatal("entry counter absent")}
 })}}
}
func TestAnnotationMismatchDistinctFromFreshAuthorizeAndBase(t *testing.T){
 expected:=map[string][]string{
  "PUBLIC_ANNOTATION":{"PUBLIC_SNAPSHOT_DIFFERENCE.FORBIDDEN","DIFF_KB_POLICY_ANNOTATION.NONE"},
  "AUTHORIZE_OPAQUE":{"PUBLIC_FRESH_AUTHORIZE_ERROR.OPAQUE_UNTYPED"},
  "AUTHORIZE_DATABASE":{"PUBLIC_FRESH_AUTHORIZE_ERROR.DATABASE_SQLSTATE"},
  "PUBLIC_BASE_READ":{"TARGET_PUBLIC_BASE_READ_ERROR.OPAQUE_UNTYPED"},
  "PUBLIC_BASE_SEARCH":{"TARGET_PUBLIC_BASE_SEARCH_ERROR.OPAQUE_UNTYPED"},
  "PRIVATE_SNAPSHOT":{"TARGET_PRIVATE_SNAPSHOT_DIFFERENCE.FORBIDDEN","DIFF_KB_POLICY_ANNOTATION.NONE"},
 }
 for name,keys:=range expected{t.Run(name,func(t *testing.T){f,target,ctx:=makeFixture(name);activeFixture=f;ctx,sink:=WithPhase3FinalAuthDiagnostics(ctx)
  if target.Revalidate(ctx)==nil{t.Fatal("failure incorrectly authorized")}
  values:=sink.Snapshot();for _,key:=range keys{if values[key]!=1{t.Fatal("expected fixed diagnostic missing")}}
  if name=="PUBLIC_ANNOTATION"&&values["DIFF_KB_POLICY_AUTHORITY.NONE"]!=0{t.Fatal("annotation mislabeled policy authority")}
 })}
}
func TestPublicNilGrantNilContextPreservesError(t *testing.T){r:=&EnterprisePublicReader{}
 if r.RevalidateOriginal(nil,nil)!=r.Revalidate(nil,nil){t.Fatal("nil grant behavior changed")}
}
func TestSinkSnapshotOwnsItsOutput(t *testing.T){ctx,sink:=WithPhase3FinalAuthDiagnostics(context.Background());phase3FinalRecordFailure(ctx,phase3TARGET_ENTER,nil)
 first:=sink.Snapshot();first["TARGET_ENTER.NONE"]=999;if sink.Snapshot()["TARGET_ENTER.NONE"]!=1{t.Fatal("export mutates sink")}
}
