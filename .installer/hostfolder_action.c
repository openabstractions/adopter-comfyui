/* Setup derives the current target; removal uses recorded directory identity.
   Selection JSON is current-user configuration, never installed ownership. */
#define OA_COMFY_ACTION_ONLY
#include "prepare_instance.c"
#include <msiquery.h>
/* FindRecords: extension.wxs reads the Panel's program and the recorded
   folder with it. */
#include <oa_records.h>

/* FindHostFolder sets OaHostBase, the selected ComfyUI folder with no
 * trailing separator, for the package's install-finish --host. Windows
 * Installer writes only the package's own fixed folder (architect ruling of
 * 2026-12-02). */
__declspec(dllexport) UINT __stdcall FindHostFolder(MSIHANDLE install)
{
    if(MsiSetPropertyW(install,L"OaHostFound",L"")!=ERROR_SUCCESS||MsiSetPropertyW(install,L"OaHostBase",L"")!=ERROR_SUCCESS)return ERROR_INSTALL_FAILURE;
    COMFY_CONTEXT *context=calloc(1,sizeof(*context));COMFY_SELECTION *selection=calloc(1,sizeof(*selection));WCHAR *folder=NULL;UINT result=ERROR_INSTALL_FAILURE;
    if(context&&selection&&context_open(context,TRUE)&&current_selection(context,&folder,selection)){
        /* Keep this picker's existing occupied-folder check and proof. */
        if(!foreign_folder(folder)&&host_base_from_folder(folder,L"custom_nodes")&&
           MsiSetPropertyW(install,L"OaHostBase",folder)==ERROR_SUCCESS&&MsiSetPropertyW(install,L"OaHostFound",L"1")==ERROR_SUCCESS)result=ERROR_SUCCESS;
    }else{
        MSIHANDLE message=MsiCreateRecord(0);
        if(message){
            if(MsiRecordSetStringW(message,0,L"Choose a ready Comfy Desktop instance in the OpenAbstractions setup, then continue installation. The saved selection is missing, expired, or its host files have changed.")==ERROR_SUCCESS)
                MsiProcessMessage(install,INSTALLMESSAGE_ERROR,message);
            MsiCloseHandle(message);
        }
    }
    free(folder);free(selection);if(context){context_close(context);free(context);}return result;
}
