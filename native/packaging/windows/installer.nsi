; Lumen's native desktop app, Windows installer. Per user and assisted (the
; folder can be changed), like electron-builder's NSIS target for the
; Electron app (oneClick: false, perMachine: false, allowElevation: false).
; Built by package.sh:
;
;   makensis -DVERSION=0.1.4 -DVERSION4=0.1.4.0 -DAPP_DIR=<folder with Lumen.exe>
;            -DOUTFILE=<setup.exe> -DICON=<icon.ico> installer.nsi
;
; Until it replaces the Electron app it installs beside it, as "Lumen Native",
; with its own folder, shortcuts and uninstall entry. Both use the same
; settings (%APPDATA%\Lumen), which uninstalling leaves alone.
;
; The in-app updater runs it with `--updated` (silent) and `--force-run` (start Lumen afterwards); on quit it runs
; it with `/S --updated`. It waits for a running Lumen to quit before
; replacing it.

Unicode true
ManifestDPIAware true
SetCompressor /SOLID lzma
RequestExecutionLevel user

!define PRODUCT "Lumen"
!define SHORTCUT "Lumen Native"
!define EXE "Lumen.exe"
!define UNINSTALLER "Uninstall Lumen.exe"
!define REG_KEY "Software\Microsoft\Windows\CurrentVersion\Uninstall\LumenNative"

Name "${PRODUCT}"
OutFile "${OUTFILE}"
InstallDir "$LOCALAPPDATA\Programs\${SHORTCUT}"
InstallDirRegKey HKCU "${REG_KEY}" "InstallLocation"
BrandingText "${PRODUCT} ${VERSION}"

!include "MUI2.nsh"
!include "FileFunc.nsh"
!include "LogicLib.nsh"

!define MUI_ICON "${ICON}"
!define MUI_UNICON "${ICON}"
!define MUI_ABORTWARNING

VIProductVersion "${VERSION4}"
VIAddVersionKey "ProductName" "${PRODUCT}"
VIAddVersionKey "FileDescription" "${PRODUCT} Setup"
VIAddVersionKey "FileVersion" "${VERSION}"
VIAddVersionKey "ProductVersion" "${VERSION}"
VIAddVersionKey "CompanyName" "esson"
VIAddVersionKey "LegalCopyright" ""

Var Updated
Var ForceRun
Var NoDesktop
Var Staged

; Only the uninstaller uses wizard pages. Interactive setup runs in Rune.
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES

!insertmacro MUI_LANGUAGE "English"

Function .onInit
  ${GetParameters} $R0
  ClearErrors
  ${GetOptions} $R0 "--updated" $R1
  ${IfNot} ${Errors}
    StrCpy $Updated "1"
    SetSilent silent
  ${EndIf}
  ClearErrors
  ${GetOptions} $R0 "--force-run" $R1
  ${IfNot} ${Errors}
    StrCpy $ForceRun "1"
  ${EndIf}
  ClearErrors
  ${GetOptions} $R0 "--no-desktop" $R1
  ${IfNot} ${Errors}
    StrCpy $NoDesktop "1"
  ${EndIf}

  ; /S (including the worker launched by setup.rs) never opens another UI.
  IfSilent worker
  SetSilent silent
  InitPluginsDir
  SetOutPath "$PLUGINSDIR"
  StrCpy $Staged "$PLUGINSDIR\${EXE}"
  Call ExtractClient
  ClearErrors
  ExecWait '"$PLUGINSDIR\${EXE}" --lumen-setup "$EXEPATH" "$INSTDIR"' $0
  IfErrors 0 +2
    StrCpy $0 1
  SetErrorLevel $0
  Quit
  worker:
FunctionEnd

; A single compressed payload for the temporary UI and the installed app.
Function ExtractClient
  File "/oname=$Staged" "${APP_DIR}\${EXE}"
FunctionEnd

; Stage on the destination volume so extraction failures leave the existing
; client intact. Wait for the updater's parent to release its running EXE.
Function ReplaceClient
  StrCpy $R2 0
  retry:
    System::Call 'kernel32::MoveFileExW(w "$Staged", w "$INSTDIR\${EXE}", i 1) i.r0 ?e'
    Pop $1
    ${If} $0 != 0
      Return
    ${EndIf}
    ${If} $1 != 32
    ${AndIf} $1 != 5
      Delete "$Staged"
      Abort "Could not replace Lumen."
    ${EndIf}
    IntOp $R2 $R2 + 1
    ${If} $R2 >= 80
      Delete "$Staged"
      SetErrorLevel 10
      Abort "Close Lumen and try again."
    ${EndIf}
    Sleep 250
    Goto retry
FunctionEnd

Section "Install"
  ClearErrors
  SetOutPath "$INSTDIR"
  GetTempFileName $Staged "$INSTDIR"
  IfErrors 0 +2
    Abort "Could not write to the install folder."
  Call ExtractClient
  Call ReplaceClient
  ClearErrors
  WriteUninstaller "$INSTDIR\${UNINSTALLER}"

  IfErrors 0 +2
    Abort "Could not write the uninstaller."
  CreateShortCut "$SMPROGRAMS\${SHORTCUT}.lnk" "$INSTDIR\${EXE}" "" "$INSTDIR\${EXE}" 0
  ${If} $Updated != "1"
  ${AndIf} $NoDesktop != "1"
    CreateShortCut "$DESKTOP\${SHORTCUT}.lnk" "$INSTDIR\${EXE}" "" "$INSTDIR\${EXE}" 0
  ${EndIf}

  WriteRegStr HKCU "${REG_KEY}" "DisplayName" "${PRODUCT} (native)"
  WriteRegStr HKCU "${REG_KEY}" "DisplayVersion" "${VERSION}"
  WriteRegStr HKCU "${REG_KEY}" "Publisher" "esson"
  WriteRegStr HKCU "${REG_KEY}" "DisplayIcon" "$INSTDIR\${EXE},0"
  WriteRegStr HKCU "${REG_KEY}" "InstallLocation" "$INSTDIR"
  WriteRegStr HKCU "${REG_KEY}" "UninstallString" '"$INSTDIR\${UNINSTALLER}"'
  WriteRegStr HKCU "${REG_KEY}" "QuietUninstallString" '"$INSTDIR\${UNINSTALLER}" /S'
  WriteRegDWORD HKCU "${REG_KEY}" "NoModify" 1
  WriteRegDWORD HKCU "${REG_KEY}" "NoRepair" 1
  ${GetSize} "$INSTDIR" "/S=0K" $0 $1 $2
  IntFmt $0 "0x%08X" $0
  WriteRegDWORD HKCU "${REG_KEY}" "EstimatedSize" "$0"

  ${If} $ForceRun == "1"
    Exec '"$INSTDIR\${EXE}"'
  ${EndIf}
SectionEnd

Section "Uninstall"
  ; Only what the installer put there: the folder may hold other files.
  Delete "$INSTDIR\${EXE}"
  Delete "$INSTDIR\${UNINSTALLER}"
  RMDir "$INSTDIR"
  Delete "$SMPROGRAMS\${SHORTCUT}.lnk"
  Delete "$DESKTOP\${SHORTCUT}.lnk"
  DeleteRegKey HKCU "${REG_KEY}"
SectionEnd
