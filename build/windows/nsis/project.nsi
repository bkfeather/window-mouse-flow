Unicode true

####
## Please note: Template replacements don't work in this file. They are provided with default defines like
## mentioned underneath.
## If the keyword is not defined, "wails_tools.nsh" will populate them.
## If they are defined here, "wails_tools.nsh" will not touch them. This allows you to use this project.nsi manually
## from outside of Wails for debugging and development of the installer.
## 
## For development first make a wails nsis build to populate the "wails_tools.nsh":
## > wails build --target windows/amd64 --nsis
## Then you can call makensis on this file with specifying the path to your binary:
## For a AMD64 only installer:
## > makensis -DARG_WAILS_AMD64_BINARY=..\..\bin\app.exe
## For a ARM64 only installer:
## > makensis -DARG_WAILS_ARM64_BINARY=..\..\bin\app.exe
## For a installer with both architectures:
## > makensis -DARG_WAILS_AMD64_BINARY=..\..\bin\app-amd64.exe -DARG_WAILS_ARM64_BINARY=..\..\bin\app-arm64.exe
####
## The following information is taken from the wails_tools.nsh file, but they can be overwritten here.
####
## !define INFO_PROJECTNAME    "my-project" # Default "window-mouse-flow"
## !define INFO_COMPANYNAME    "My Company" # Default "My Company"
## !define INFO_PRODUCTNAME    "My Product Name" # Default "My Product"
## !define INFO_PRODUCTVERSION "1.0.0"     # Default "0.1.0"
## !define INFO_COPYRIGHT      "(c) Now, My Company" # Default "© 2026, My Company"
###
## !define PRODUCT_EXECUTABLE  "Application.exe"      # Default "${INFO_PROJECTNAME}.exe"
## !define UNINST_KEY_NAME     "UninstKeyInRegistry"  # Default "${INFO_COMPANYNAME}${INFO_PRODUCTNAME}"
####
## !define REQUEST_EXECUTION_LEVEL "admin"            # Default "admin"  see also https://nsis.sourceforge.io/Docs/Chapter4.html
## !define WAILS_INSTALL_SCOPE     "user"             # Default "machine" - set to "user" for per-user install ($LOCALAPPDATA) without UAC prompt
####
## Include the wails tools
####
!include "wails_tools.nsh"

# The version information for this two must consist of 4 parts
VIProductVersion "${INFO_PRODUCTVERSION}.0"
VIFileVersion    "${INFO_PRODUCTVERSION}.0"

VIAddVersionKey "CompanyName"     "${INFO_COMPANYNAME}"
VIAddVersionKey "FileDescription" "${INFO_PRODUCTNAME} Installer"
VIAddVersionKey "ProductVersion"  "${INFO_PRODUCTVERSION}"
VIAddVersionKey "FileVersion"     "${INFO_PRODUCTVERSION}"
VIAddVersionKey "LegalCopyright"  "${INFO_COPYRIGHT}"
VIAddVersionKey "ProductName"     "${INFO_PRODUCTNAME}"

# Enable HiDPI support. https://nsis.sourceforge.io/Reference/ManifestDPIAware
ManifestDPIAware true

!include "MUI.nsh"
!include "LogicLib.nsh"

!define MUI_ICON "..\icon.ico"
!define MUI_UNICON "..\icon.ico"
# !define MUI_WELCOMEFINISHPAGE_BITMAP "resources\leftimage.bmp" #Include this to add a bitmap on the left side of the Welcome Page. Must be a size of 164x314
!define MUI_FINISHPAGE_NOAUTOCLOSE # Wait on the INSTFILES page so the user can take a look into the details of the installation steps
!define MUI_ABORTWARNING # This will warn the user if they exit from the installer.

!insertmacro MUI_PAGE_WELCOME # Welcome to the installer page.
# !insertmacro MUI_PAGE_LICENSE "resources\eula.txt" # Adds a EULA page to the installer
!insertmacro MUI_PAGE_DIRECTORY # In which folder install page.
!insertmacro MUI_PAGE_INSTFILES # Installing page.
!insertmacro MUI_PAGE_FINISH # Finished installation page.

!insertmacro MUI_UNPAGE_INSTFILES # Uninstalling page

!insertmacro MUI_LANGUAGE "English" # Set the Language of the installer

## The following two statements can be used to sign the installer and the uninstaller. The path to the binaries are provided in %1
#!uninstfinalize 'signtool --file "%1"'
#!finalize 'signtool --file "%1"'

Name "${INFO_PRODUCTNAME}"
OutFile "..\..\..\bin\${INFO_PROJECTNAME}-${ARCH}-installer.exe" # Name of the installer's file.
!if "${WAILS_INSTALL_SCOPE}" == "user"
    InstallDir "$LOCALAPPDATA\Programs\${INFO_PRODUCTNAME}"
!else
    InstallDir "$PROGRAMFILES64\${INFO_COMPANYNAME}\${INFO_PRODUCTNAME}"
!endif
ShowInstDetails show # This will always show the installation details.

Function .onInit
   !insertmacro wails.checkArchitecture
FunctionEnd

Section
    !insertmacro wails.setShellContext

    !insertmacro wails.webview2runtime

    ; Close any running instances (GUI app, helper service and its workers) so
    ; the executable files are not locked while being replaced.
    nsExec::Exec '"$SYSDIR\taskkill.exe" /F /IM "${PRODUCT_EXECUTABLE}"'
    Sleep 500

    ; Remove the old elevated-start scheduled task so the new version recreates it
    ; with the current install path the next time the app enables admin startup.
    nsExec::Exec '"$SYSDIR\schtasks.exe" /Delete /TN "WindowMouseFlowElevated" /F'

    ; Stop and remove existing permission helper services before replacing files
    ; (their SYSTEM workers run from $INSTDIR\${PRODUCT_EXECUTABLE} and would lock the exe).
    ; Also removes the legacy GoDeskFlowHelper service from versions <= 1.2.0.
    ; Only touch a service when it is already registered, so a first-time install
    ; does not log "sc stop/delete: error 1060" in the installer details.
    !if "${WAILS_INSTALL_SCOPE}" != "user"
        ClearErrors
        ReadRegStr $0 HKLM "SYSTEM\CurrentControlSet\Services\WindowMouseFlowHelper" "ImagePath"
        ${If} $0 != ""
            nsExec::ExecToLog '"$SYSDIR\sc.exe" stop WindowMouseFlowHelper'
            Sleep 1000
            nsExec::ExecToLog '"$SYSDIR\sc.exe" delete WindowMouseFlowHelper'
            Sleep 400
        ${EndIf}
        ClearErrors
        ReadRegStr $0 HKLM "SYSTEM\CurrentControlSet\Services\GoDeskFlowHelper" "ImagePath"
        ${If} $0 != ""
            nsExec::ExecToLog '"$SYSDIR\sc.exe" stop GoDeskFlowHelper'
            Sleep 1000
            nsExec::ExecToLog '"$SYSDIR\sc.exe" delete GoDeskFlowHelper'
            Sleep 400
        ${EndIf}
    !endif

    SetOutPath $INSTDIR

    !insertmacro wails.files

    ; Register and start the SYSTEM permission helper service. It injects input
    ; on the UAC secure desktop and into elevated windows for this machine as a
    ; controlled client (requires the admin token of a machine-scope install).
    !if "${WAILS_INSTALL_SCOPE}" != "user"
        nsExec::ExecToLog '"$INSTDIR\${PRODUCT_EXECUTABLE}" --install-helper-silent'
        DetailPrint "Permission helper service installed (WindowMouseFlowHelper)"
    !endif

    CreateShortcut "$SMPROGRAMS\${INFO_PRODUCTNAME}.lnk" "$INSTDIR\${PRODUCT_EXECUTABLE}"
    CreateShortCut "$DESKTOP\${INFO_PRODUCTNAME}.lnk" "$INSTDIR\${PRODUCT_EXECUTABLE}"

    ; Autostart on login: write the current user's Run key (same location and
    ; value name as the in-app "Auto start" toggle, so the app can turn it off).
    ; The value name matches the Wails autostart slug of the app name
    ; "WindowMouseFlow"; the legacy "godeskflow" value is removed on upgrade.
    SetRegView 64
    WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "windowmouseflow" "$\"$INSTDIR\${PRODUCT_EXECUTABLE}$\""
    DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "godeskflow"
    DetailPrint "Autostart enabled: $INSTDIR\${PRODUCT_EXECUTABLE}"

    !insertmacro wails.associateFiles
    !insertmacro wails.associateCustomProtocols
    
    !insertmacro wails.writeUninstaller
SectionEnd

Section "uninstall"
    !insertmacro wails.setShellContext

    ; Close any running instances before removing files.
    nsExec::Exec '"$SYSDIR\taskkill.exe" /F /IM "${PRODUCT_EXECUTABLE}"'
    Sleep 500

    ; Remove the elevated-start scheduled task.
    nsExec::ExecToLog '"$SYSDIR\schtasks.exe" /Delete /TN "WindowMouseFlowElevated" /F'

    ; Stop and remove the permission helper services (only if registered).
    !if "${WAILS_INSTALL_SCOPE}" != "user"
        ClearErrors
        ReadRegStr $0 HKLM "SYSTEM\CurrentControlSet\Services\WindowMouseFlowHelper" "ImagePath"
        ${If} $0 != ""
            nsExec::ExecToLog '"$SYSDIR\sc.exe" stop WindowMouseFlowHelper'
            Sleep 1000
            nsExec::ExecToLog '"$SYSDIR\sc.exe" delete WindowMouseFlowHelper'
        ${EndIf}
        ClearErrors
        ReadRegStr $0 HKLM "SYSTEM\CurrentControlSet\Services\GoDeskFlowHelper" "ImagePath"
        ${If} $0 != ""
            nsExec::ExecToLog '"$SYSDIR\sc.exe" stop GoDeskFlowHelper'
            Sleep 1000
            nsExec::ExecToLog '"$SYSDIR\sc.exe" delete GoDeskFlowHelper'
        ${EndIf}
    !endif

    RMDir /r "$AppData\${PRODUCT_EXECUTABLE}" # Remove the WebView2 DataPath

    RMDir /r $INSTDIR

    Delete "$SMPROGRAMS\${INFO_PRODUCTNAME}.lnk"
    Delete "$DESKTOP\${INFO_PRODUCTNAME}.lnk"

    ; Remove the autostart entry (only if it still points at this installation),
    ; plus the legacy value name used by GoDeskFlow <= 1.2.0.
    SetRegView 64
    ReadRegStr $0 HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "windowmouseflow"
    ${If} $0 == "$\"$INSTDIR\${PRODUCT_EXECUTABLE}$\""
        DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "windowmouseflow"
    ${EndIf}
    DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "godeskflow"

    !insertmacro wails.unassociateFiles
    !insertmacro wails.unassociateCustomProtocols

    !insertmacro wails.deleteUninstaller
SectionEnd
