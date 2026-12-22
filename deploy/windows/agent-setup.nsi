; Build from repository root with makensis -NOCD -DARCH=... -DVERSION=... .
Unicode True
RequestExecutionLevel admin
ManifestDPIAware true
SetCompressor /SOLID lzma
Name "Duobei Agent ${VERSION} (${ARCH})"
OutFile "release-assets/duobei-agent-setup-windows-${ARCH}.exe"
!include "MUI2.nsh"
!include "nsDialogs.nsh"
!include "x64.nsh"
Var PanelField
Var CodeField
Var Panel
Var Code
Page custom Settings ReadSettings
!insertmacro MUI_PAGE_INSTFILES
!define MUI_FINISHPAGE_TEXT "Duobei Agent 已安装。请回到面板的「设备」列表确认在线状态。"
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_LANGUAGE "SimpChinese"

Function .onInit
  !if "${ARCH}" == "amd64"
    ${IfNot} ${IsNativeAMD64}
  !else
    ${IfNot} ${IsNativeARM64}
  !endif
    MessageBox MB_ICONSTOP "此安装包仅适用于 Windows ${ARCH}，请在面板选择正确的架构。"
    Abort
  ${EndIf}
FunctionEnd

Function Settings
  !insertmacro MUI_HEADER_TEXT "连接到多备一份" "仅用于首次安装。安装后 DuobeiAgent 服务将自动启动。"
  nsDialogs::Create 1018
  Pop $0
  ${If} $0 == error
    Abort
  ${EndIf}
  ${NSD_CreateLabel} 0 0 100% 14u "面板地址（例如 https://panel.example.com）"
  Pop $0
  ${NSD_CreateText} 0 17u 100% 15u ""
  Pop $PanelField
  ${NSD_CreateLabel} 0 44u 100% 14u "一次性接入码（Enrollment code）"
  Pop $0
  ${NSD_CreatePassword} 0 61u 100% 15u ""
  Pop $CodeField
  ${NSD_CreateLabel} 0 90u 100% 48u "从「设备 → 添加设备 → Windows」复制面板地址和接入码。请确认目标地址可信。接入码不会保存在服务参数中。"
  Pop $0
  ${NSD_SetFocus} $PanelField
  nsDialogs::Show
FunctionEnd

Function ReadSettings
  ${NSD_GetText} $PanelField $Panel
  ${NSD_GetText} $CodeField $Code
  ${If} $Panel == ""
  ${OrIf} $Code == ""
    MessageBox MB_ICONEXCLAMATION "请填写面板地址和接入码。"
    Abort
  ${EndIf}
FunctionEnd

Section "Agent"
  InitPluginsDir
  SetOutPath "$PLUGINSDIR"
  File "dist/duobei-agent_${VERSION}_windows_${ARCH}/duobei-agent.exe"
  DetailPrint "正在注册设备并安装服务…"
  ; No shell, no command-line secrets, no persistent environment variables.
  StrCpy $2 $Panel
  StrCpy $3 $Code
  StrCpy $Code ""
  System::Call 'kernel32::SetEnvironmentVariableW(w "DUOBEI_SETUP_PANEL", w r2)i.r0'
  System::Call 'kernel32::SetEnvironmentVariableW(w "DUOBEI_SETUP_CODE", w r3)i.r1'
  StrCpy $2 ""
  StrCpy $3 ""
  ${If} $0 == 1
  ${AndIf} $1 == 1
    nsExec::ExecToStack '"$PLUGINSDIR\duobei-agent.exe" install-service'
    Pop $0
    Pop $1
  ${Else}
    StrCpy $0 "error"
    StrCpy $1 "无法传递配对信息"
  ${EndIf}
  System::Call 'kernel32::SetEnvironmentVariableW(w "DUOBEI_SETUP_PANEL", p 0)'
  System::Call 'kernel32::SetEnvironmentVariableW(w "DUOBEI_SETUP_CODE", p 0)'
  ${If} $0 != 0
    MessageBox MB_ICONSTOP "安装未完成，请核对信息及系统服务。$\r$\n$1"
    SetErrorLevel 1
    Abort
  ${EndIf}
SectionEnd
