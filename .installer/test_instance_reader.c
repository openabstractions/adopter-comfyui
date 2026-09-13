#include <assert.h>
#include <stdio.h>
#include "instance_reader.h"

#ifdef OA_COMFY_PREPARATION_TESTS
#include <msiquery.h>
#include <shlobj.h>
#include <shlwapi.h>
#include <wintrust.h>
#include <strsafe.h>
#include <user_token.h>
static const WCHAR *test_root;
static WCHAR test_found[4];
static WCHAR test_base[32768];
static unsigned test_launches,test_dialogs;
static BOOL test_deny_primary;
static unsigned test_denied_primary_queries;
static BOOL WINAPI fixture_process_token(HANDLE process,DWORD access,PHANDLE token)
{if(test_deny_primary){test_denied_primary_queries++;SetLastError(ERROR_ACCESS_DENIED);return FALSE;}return OpenProcessToken(process,access,token);}
static HRESULT WINAPI fixture_known_folder(REFKNOWNFOLDERID folder,DWORD flags,HANDLE token,PWSTR *out)
{(void)folder;(void)flags;(void)token;size_t bytes=(wcslen(test_root)+1)*sizeof(WCHAR);*out=CoTaskMemAlloc(bytes);if(!*out)return E_OUTOFMEMORY;CopyMemory(*out,test_root,bytes);return S_OK;}
static LSTATUS WINAPI fixture_open_user(REGSAM access,PHKEY key){(void)access;*key=(HKEY)(ULONG_PTR)123;return ERROR_SUCCESS;}
static LSTATUS WINAPI fixture_close_key(HKEY key){(void)key;return ERROR_SUCCESS;}
static LSTATUS WINAPI fixture_registry(HKEY key,LPCWSTR sub,LPCWSTR value,DWORD flags,LPDWORD type,PVOID data,LPDWORD size)
{
    (void)key;(void)flags;(void)type;
    if(!sub||wcsstr(sub,L"Extensions"))return ERROR_FILE_NOT_FOUND;
    WCHAR *text=calloc(32768,sizeof(WCHAR));if(!text)return ERROR_NOT_ENOUGH_MEMORY;
    if(!wcscmp(value,L"DisplayVersion"))wcscpy_s(text,32768,L"1.1.8");
    else if(!wcscmp(value,L"DisplayIcon"))swprintf_s(text,32768,L"%s\\Desktop\\Comfy Desktop.exe,0",test_root);
    else {free(text);return ERROR_FILE_NOT_FOUND;}
    DWORD bytes=(DWORD)((wcslen(text)+1)*sizeof(WCHAR));if(*size<bytes){free(text);return ERROR_MORE_DATA;}CopyMemory(data,text,bytes);free(text);*size=bytes;return ERROR_SUCCESS;
}
static LSTATUS WINAPI fixture_open_key(HKEY key,LPCWSTR sub,DWORD options,REGSAM access,PHKEY result)
{(void)key;(void)sub;(void)options;(void)access;(void)result;return ERROR_FILE_NOT_FOUND;}
static UINT WINAPI fixture_get_property(MSIHANDLE handle,LPCWSTR name,LPWSTR value,LPDWORD size)
{
    assert(handle==1||handle==2);
    const WCHAR *source;
    (void)name;source=L""; /* Only FindRecords reads a property; no case here runs it. */
    DWORD length=(DWORD)wcslen(source);
    if(*size<=length){*size=length;return ERROR_MORE_DATA;}
    CopyMemory(value,source,(length+1)*sizeof(WCHAR));*size=length;return ERROR_SUCCESS;
}
static LONG WINAPI fixture_trust(HWND window,GUID *policy,LPVOID data){(void)window;(void)policy;(void)data;return ERROR_SUCCESS;}
static INT_PTR WINAPI fixture_dialog(HINSTANCE module,LPCWSTR resource,HWND parent,DLGPROC callback,LPARAM argument)
{(void)module;(void)resource;(void)parent;(void)callback;(void)argument;test_dialogs++;return ERROR_INSTALL_USEREXIT;}
static BOOL WINAPI fixture_launch(LPCWSTR app,LPWSTR args,LPSECURITY_ATTRIBUTES process,LPSECURITY_ATTRIBUTES thread,BOOL inherit,DWORD flags,LPVOID environment,LPCWSTR cwd,LPSTARTUPINFOW startup,LPPROCESS_INFORMATION output)
{(void)app;(void)args;(void)process;(void)thread;(void)inherit;(void)flags;(void)environment;(void)cwd;(void)startup;(void)output;test_launches++;return FALSE;}
static UINT WINAPI fixture_property(MSIHANDLE handle,LPCWSTR name,LPCWSTR value)
{
    assert(handle==1||handle==2);
    if(!wcscmp(name,L"OaHostFound"))wcscpy_s(test_found,4,value);
    else if(!wcscmp(name,L"OaHostBase"))wcscpy_s(test_base,32768,value);
    else assert(0);return ERROR_SUCCESS;
}
static MSIHANDLE WINAPI fixture_record(UINT fields){assert(fields==0);return 99;}
static UINT WINAPI fixture_record_string(MSIHANDLE handle,UINT field,LPCWSTR text){assert(handle==99&&field==0&&wcsstr(text,L"saved selection"));return ERROR_SUCCESS;}
static int WINAPI fixture_message(MSIHANDLE install,INSTALLMESSAGE kind,MSIHANDLE record){assert((install==1||install==2)&&kind==INSTALLMESSAGE_ERROR&&record==99);return 0;}
static UINT WINAPI fixture_close_record(MSIHANDLE record){assert(record==99);return ERROR_SUCCESS;}
#define SHGetKnownFolderPath fixture_known_folder
#define RegOpenCurrentUser fixture_open_user
#define RegCloseKey fixture_close_key
#define RegGetValueW fixture_registry
#define RegOpenKeyExW fixture_open_key
#define WinVerifyTrust fixture_trust
#define DialogBoxParamW fixture_dialog
#define CreateProcessW fixture_launch
#define MsiSetPropertyW fixture_property
#define MsiGetPropertyW fixture_get_property
#define MsiCreateRecord fixture_record
#define MsiRecordSetStringW fixture_record_string
#define MsiProcessMessage fixture_message
#define MsiCloseHandle fixture_close_record
#define OpenProcessToken fixture_process_token
#define wWinMain fixture_helper_main
#include "prepare_instance.c"
#include "hostfolder_action.c"
#undef wWinMain
static void fixture_write(const WCHAR *path,const void *bytes,DWORD size)
{HANDLE file=CreateFileW(path,GENERIC_WRITE,0,NULL,CREATE_ALWAYS,FILE_ATTRIBUTE_NORMAL,NULL);assert(file!=INVALID_HANDLE_VALUE);DWORD written;assert(WriteFile(file,bytes,size,&written,NULL)&&written==size);CloseHandle(file);}
static void fixture_selection(const WCHAR *path,COMFY_SELECTION *selection)
{
    char *bytes=calloc(SELECTION_LIMIT,1),escaped[1600];assert(bytes);size_t used=0;bytes[used++]='{';
    for(size_t i=0;i<16;i++){assert(escape_json(selection->fields[i],escaped,sizeof(escaped)));int count=sprintf_s(bytes+used,SELECTION_LIMIT-used,"%s\"%s\":\"%s\"",i?",":"",selection_keys[i],escaped);assert(count>0);used+=(size_t)count;}
    bytes[used++]='}';fixture_write(path,bytes,(DWORD)used);free(bytes);
}
static int fixture_publish(COMFY_CONTEXT *context,const WCHAR *mode,const WCHAR *id)
{
    OA_COMFY_INSTANCE *item=calloc(1,sizeof(*item));COMFY_FILE record={0};WCHAR *folder=NULL;COMFY_SHOWN shown;int ok=0;
    if(item&&resolve_instance(context,mode,id,item,&record,&folder)&&shown_record(&record,&shown))ok=publish_selection(context,mode,id,&shown);
    free(item);free(folder);close_file(&record);return ok;
}
static void fixed_picker_receiving(const WCHAR *root)
{
    WCHAR *path=calloc(32768,sizeof(WCHAR));assert(path);
    assert(swprintf_s(path,32768,L"%s\\backend\\ComfyUI\\custom_nodes\\comfyui-openabstractions",root)>0);
    assert(CreateDirectoryW(path,NULL));
    wcscpy_s(test_base,32768,L"stale fixture base");
    assert(FindHostFolder(2)==ERROR_INSTALL_FAILURE&&!*test_found&&!*test_base);
    assert(RemoveDirectoryW(path)); /* The picker left the occupied folder in place. */
    assert(swprintf_s(path,32768,L"%s\\backend\\ComfyUI",root)>0);
    assert(FindHostFolder(2)==ERROR_SUCCESS&&!wcscmp(test_found,L"1")&&!wcscmp(test_base,path));

    /* A changed instance record invalidates the previously valid selection. */
    assert(swprintf_s(path,32768,L"%s\\%s",root,OA_COMFY_RECORDS)>0);
    HANDLE changed=CreateFileW(path,GENERIC_WRITE,0,NULL,OPEN_EXISTING,0,NULL);assert(changed!=INVALID_HANDLE_VALUE);
    DWORD written;assert(WriteFile(changed,"[]",2,&written,NULL)&&written==2&&SetEndOfFile(changed));CloseHandle(changed);
    assert(FindHostFolder(2)==ERROR_INSTALL_FAILURE&&!*test_found&&!*test_base);
    assert(test_launches==0);free(path);
    puts("PASS: fixed picker rejects an occupied folder and an invalidated selection; a fresh folder sets only the host base and found flag");
}

static DWORD WINAPI run_fixed_picker_fixture(void *argument)
{
    const WCHAR *root=argument;
    /* The harness supplies a disposable root and its own standalone record. */
    OA_COMFY_INSTANCE *item=calloc(1,sizeof(*item));assert(item);
    WCHAR *base=calloc(32768,sizeof(WCHAR));assert(base);
    assert(oa_comfy_plain(root,TRUE)&&swprintf_s(base,32768,L"%s\\backend\\ComfyUI",root)>0);
    assert(oa_comfy_read(root,L"one",item)==1&&!item->adopted&&!wcscmp(item->base,base));
    free(base);free(item);
    test_root=root;
    COMFY_CONTEXT *context=calloc(1,sizeof(*context));assert(context&&context_open(context,FALSE));
    assert(fixture_publish(context,L"standalone",L"one"));
    fixed_picker_receiving(root);
    context_close(context);free(context);
    return 0;
}

static void preparation_receiving(const WCHAR *root)
{
    test_root=root;WCHAR guided[]=L"--guided",verify[]=L"--verify-only";
    assert(fixture_helper_main(NULL,NULL,verify,0)==ERROR_INSTALL_FAILURE);
    assert(fixture_helper_main(NULL,NULL,guided,0)==ERROR_INSTALL_USEREXIT);
    assert(test_dialogs==1&&test_launches==0);
    COMFY_CONTEXT *context=calloc(1,sizeof(*context));assert(context&&context_open(context,FALSE));
    /* Actual ordinary token facts remain the receiver identity. A service
       primary is accepted only with that checked current impersonation. */
    assert(ImpersonateSelf(SecurityImpersonation));HANDLE thread=NULL;TOKEN_FACTS originalUser={0},service;
    assert(OpenThreadToken(GetCurrentThread(),TOKEN_QUERY,TRUE,&thread)&&token_facts(thread,&originalUser)&&ordinary_user(&originalUser));CloseHandle(thread);assert(RevertToSelf());
    service=originalUser;DWORD systemSize=sizeof(service.sid);assert(CreateWellKnownSid(WinLocalSystemSid,NULL,service.sid,&systemSize));service.service=TRUE;service.elevated=TRUE;service.integrity=SECURITY_MANDATORY_SYSTEM_RID;
    assert(receiving_user(&service,&originalUser,TRUE));assert(!receiving_user(&service,&originalUser,FALSE));assert(!receiving_user(&service,&service,TRUE));
    OA_COMFY_INSTANCE *shownItem=calloc(1,sizeof(*shownItem));COMFY_FILE displayed={0};WCHAR *shownFolder=NULL;COMFY_SHOWN shown;
    assert(shownItem&&resolve_instance(context,L"standalone",L"one",shownItem,&displayed,&shownFolder)&&shown_record(&displayed,&shown));
    char *displayedBytes=calloc(displayed.size+1,1);assert(displayedBytes);memcpy(displayedBytes,displayed.bytes,displayed.size);size_t displayedSize=displayed.size;close_file(&displayed);free(shownItem);free(shownFolder);
    WCHAR *displayedPath=calloc(32768,sizeof(WCHAR));assert(displayedPath);swprintf_s(displayedPath,32768,L"%s\\%s",root,OA_COMFY_RECORDS);
    char *shownName=strstr(displayedBytes,"fixture");assert(shownName);*shownName='F';fixture_write(displayedPath,displayedBytes,(DWORD)displayedSize);
    assert(!publish_selection(context,L"standalone",L"one",&shown)); /* Same ID, changed displayed name refuses. */
    *shownName='f';fixture_write(displayedPath,displayedBytes,(DWORD)displayedSize);free(displayedBytes);free(displayedPath);
    assert(GetFileAttributesW(context->selection)==INVALID_FILE_ATTRIBUTES);
    {OA_NATIVE_FILE parent={0};int directoryReady=ensure_directory(context,&parent);DWORD directoryError=GetLastError();oa_native_close(&parent);fprintf(stderr,"fixture selection parent ready=%d error=%lu\n",directoryReady,directoryError);assert(directoryReady);}
    {int published=fixture_publish(context,L"standalone",L"one");if(!published)fprintf(stderr,"fixture publish error=%lu\n",GetLastError());assert(published);}
    assert(!fixture_publish(context,L"standalone",L"one")); /* Live parent prevents replacement. */
    assert(fixture_helper_main(NULL,NULL,verify,0)==0);
    wcscpy_s(test_found,4,L"bad");wcscpy_s(test_base,32768,L"C:\\untrusted-property");
    assert(ImpersonateSelf(SecurityImpersonation));test_deny_primary=TRUE;
    assert(FindHostFolder(1)==ERROR_SUCCESS&&!wcscmp(test_found,L"1")&&wcscmp(test_base,L"C:\\untrusted-property"));
    test_deny_primary=FALSE;assert(RevertToSelf());assert(test_denied_primary_queries==0);
    COMFY_FILE original={0};assert(open_file(context->selection,SELECTION_LIMIT,FALSE,&original));
    char *saved=malloc(original.size);assert(saved);memcpy(saved,original.bytes,original.size);DWORD savedSize=(DWORD)original.size;
    WCHAR *other=calloc(32768,sizeof(WCHAR));assert(other);swprintf_s(other,32768,L"%s.other",context->selection);
    assert(!MoveFileExW(context->selection,other,0)); /* Stable handle forbids replacement. */
    close_file(&original);
    COMFY_SELECTION *selection=calloc(1,sizeof(*selection));COMFY_FILE changedSelection={0};assert(selection&&open_file(context->selection,SELECTION_LIMIT,FALSE,&changedSelection)&&strict_selection(&changedSelection,selection));close_file(&changedSelection);
    wcscpy_s(selection->fields[0],257,L"2");fixture_selection(context->selection,selection);
    assert(!fixture_publish(context,L"standalone",L"one"));assert(FindHostFolder(2)==ERROR_INSTALL_FAILURE&&!*test_found&&!*test_base);
    fixture_write(context->selection,saved,savedSize);assert(open_file(context->selection,SELECTION_LIMIT,FALSE,&changedSelection)&&strict_selection(&changedSelection,selection));close_file(&changedSelection);
    ULONGLONG old=now_time()-SELECTION_LIFETIME-10000000;swprintf_s(selection->fields[2],257,L"%llu",old);swprintf_s(selection->fields[3],257,L"%llu",old+SELECTION_LIFETIME);fixture_selection(context->selection,selection);
    assert(fixture_helper_main(NULL,NULL,verify,0)==ERROR_INSTALL_FAILURE);assert(!fixture_publish(context,L"standalone",L"one")); /* Expiry never steals a live owner's file. */
    fixture_write(context->selection,saved,savedSize);assert(open_file(context->selection,SELECTION_LIMIT,FALSE,&changedSelection)&&strict_selection(&changedSelection,selection));close_file(&changedSelection);
    wcscpy_s(selection->fields[6],257,L"S-1-5-21-9");fixture_selection(context->selection,selection);assert(FindHostFolder(2)==ERROR_INSTALL_FAILURE&&!*test_found&&!*test_base);
    fixture_write(context->selection,saved,savedSize);
    assert(CreateHardLinkW(other,context->selection,NULL));assert(fixture_helper_main(NULL,NULL,verify,0)==ERROR_INSTALL_FAILURE);assert(!fixture_publish(context,L"standalone",L"one"));assert(DeleteFileW(other));
    assert(open_file(context->selection,SELECTION_LIMIT,FALSE,&changedSelection)&&strict_selection(&changedSelection,selection));close_file(&changedSelection);
    swprintf_s(selection->fields[5],257,L"%llu",context->parent_created+1);fixture_selection(context->selection,selection);
    assert(fixture_publish(context,L"standalone",L"one")); /* Proven PID creation mismatch retires the exact checked file. */
    free(selection);free(saved);free(other);
    fixed_picker_receiving(root);
    assert(test_launches==0);context_close(context);free(context);
    puts("PASS: actual helper verify/cancel/publish, live concurrency and both MSI receiving calls; registry/trust/UI/process APIs are inert fixture replacements");
}
#endif

static OA_COMFY_INSTANCE instance;
static const char *ready="[{\"id\":\"one\",\"name\":\"Render \\u03a9\",\"sourceId\":\"standalone\",\"status\":\"installed\",\"installPath\":\"D:\\\\GPU\"}]";
static int parse(const char *text,const WCHAR *id) {return oa_comfy_instance(text,strlen(text),id,&instance);}
static DWORD WINAPI run_fixture(void *argument)
{
    const WCHAR *fixture=argument; /* Only the caller-owned fixture directory is read. */
    assert(parse(ready,L"one")==1);
    assert(!wcscmp(instance.name,L"Render \x03a9"));
    assert(!wcscmp(instance.base,L"D:\\GPU\\backend\\ComfyUI"));
    assert(!wcscmp(instance.source,L"D:\\GPU\\backend\\ComfyUI\\main.py"));
    assert(!wcscmp(instance.python,L"D:\\GPU\\backend\\standalone-env\\python.exe"));
    assert(parse(ready,L"absent")==0);
    assert(parse("[]",L"one")==0);
    assert(parse("{}",L"one")==-1);
    assert(parse("[{\"id\":\"one\",\"name\":\"x\",\"sourceId\":\"standalone\",\"status\":\"installing\",\"installPath\":\"C:\\\\x\"}]",L"one")==2);
    assert(parse("[{\"id\":\"one\",\"name\":\"x\",\"sourceId\":\"cloud\",\"status\":\"installed\",\"installPath\":\"C:\\\\x\"}]",L"one")==2);
    assert(parse("[{\"id\":\"one\",\"name\":\"x\",\"sourceId\":\"standalone\"},{\"id\":\"one\",\"name\":\"y\",\"sourceId\":\"standalone\"}]",L"absent")==-1);
    const char *bad[]={"[{},]","[1]","[{\"id\":\"a\",\"name\":\"x\",\"sourceId\":\"standalone\",\"x\":1..2}]","[] trailing","[", "[{\"id\":\"a\\u0000b\",\"name\":\"x\",\"sourceId\":\"standalone\"}]"};
    for(size_t i=0;i<sizeof(bad)/sizeof(bad[0]);i++) assert(parse(bad[i],L"one")==-1);
    assert(oa_comfy_instance("[]",MAX_CONFIG+1,L"one",&instance)==-1);
    char *many=calloc(100000,1); assert(many); strcpy_s(many,100000,"[");
    for(int i=0;i<257;i++){char entry[200];sprintf_s(entry,sizeof(entry),"%s{\"id\":\"%d\",\"name\":\"x\",\"sourceId\":\"standalone\"}",i?",":"",i);strcat_s(many,100000,entry);}
    strcat_s(many,100000,"]");assert(parse(many,L"absent")==-1);free(many);
    assert(parse("[{\"id\":\"old\",\"name\":\"Adopted\",\"sourceId\":\"standalone\",\"status\":\"installed\",\"installPath\":\"E:\\\\wrapper\",\"adopted\":true,\"adoptedBaseDir\":\"D:\\\\legacy\",\"adoptedPythonPath\":\"D:\\\\legacy\\\\.venv\\\\Scripts\\\\python.exe\"}]",L"old")==1);
    assert(instance.adopted && !wcscmp(instance.base,L"D:\\legacy"));
    assert(!wcscmp(instance.source,L"E:\\wrapper\\ComfyUI\\main.py"));
    assert(parse("[{\"id\":\"old\",\"name\":\"x\",\"sourceId\":\"standalone\",\"status\":\"installed\",\"installPath\":\"D:\\\\x\",\"adopted\":true}]",L"old")==-1);
    const char *legacy="{\"basePath\":\"D:\\\\legacy\"}";
    assert(parse(legacy,L"legacy")==-1);
    assert(oa_comfy_legacy(legacy,strlen(legacy),&instance));
    assert(!wcscmp(instance.id,L"legacy"));
    ZeroMemory(&instance,sizeof(instance));instance.ready=TRUE;
    swprintf_s(instance.base,32768,L"%s\\ComfyUI",fixture);
    swprintf_s(instance.source,32768,L"%s\\main.py",instance.base);
    swprintf_s(instance.python,32768,L"%s\\.venv\\Scripts\\python.exe",instance.base);
    WCHAR *folder=NULL;assert(oa_comfy_paths(&instance,&folder));free(folder);
    WCHAR *separator=wcsrchr(instance.python,L'\\');assert(separator);*separator=L'/';
    assert(!oa_comfy_plain(instance.python,FALSE)); /* File exists; mixed separator itself must refuse. */
    wcscpy_s(instance.python,32768,L"\\\\server\\share\\python.exe");assert(!oa_comfy_paths(&instance,&folder));
    swprintf_s(instance.python,32768,L"%s\\missing.exe",instance.base);assert(!oa_comfy_paths(&instance,&folder));
    swprintf_s(instance.python,32768,L"%s\\link/python.exe",instance.base);assert(!oa_comfy_paths(&instance,&folder));
    assert(!wcscmp(OA_COMFY_RECORDS,L"Comfy Desktop\\installations.json"));
    assert(oa_comfy_read(fixture,L"one",&instance)==1);
    assert(oa_comfy_read(fixture,L"absent",&instance)==0);
    /* Exercise the shared generic consumer functions as well. */
    assert(!same_folder(L"C:\\",L"",L"fixture"));
#ifdef OA_COMFY_PREPARATION_TESTS
    preparation_receiving(fixture);
#endif
    puts("PASS: managed, adopted, explicit legacy, Unicode/custom drive, duplicate/malformed/bounds/readiness and fixture filesystem");
    return 0;
}
int wmain(int argc,WCHAR **argv)
{
    LPTHREAD_START_ROUTINE run=run_fixture;
    if(argc!=2){
#ifdef OA_COMFY_PREPARATION_TESTS
        if(argc!=3||wcscmp(argv[2],L"--fixed-picker"))return 2;
        run=run_fixed_picker_fixture;
#else
        return 2;
#endif
    }
    HANDLE thread=CreateThread(NULL,64*1024,run,argv[1],STACK_SIZE_PARAM_IS_A_RESERVATION,NULL);
    assert(thread);
    assert(WaitForSingleObject(thread,15000)==WAIT_OBJECT_0);
    DWORD code=1;assert(GetExitCodeThread(thread,&code));CloseHandle(thread);
    return (int)code;
}
