; PARENT is an absolute directory with a trailing backslash (including at
; drive roots). Return only a directory created by this invocation, or "".
!macro CreateCageStage PARENT OUT
  Push $9
  ClearErrors
  GetTempFileName ${OUT} "${PARENT}"
  ${IfNot} ${Errors}
    Delete "${OUT}"
    ${IfNot} ${Errors}
      System::Call 'kernel32::CreateDirectoryW(w "${OUT}", p 0) i .r9'
      ${If} $9 == 0
        StrCpy ${OUT} ""
      ${EndIf}
    ${Else}
      StrCpy ${OUT} ""
    ${EndIf}
  ${Else}
    StrCpy ${OUT} ""
  ${EndIf}
  Pop $9
!macroend

; The fresh-install drive preference requires the same permissions as staging.
!macro PreferWritableInstallParent PARENT DEST
  !insertmacro CreateCageStage "${PARENT}" $1
  ${If} $1 != ""
    ClearErrors
    RMDir "$1"
    ${IfNot} ${Errors}
      StrCpy $INSTDIR "${DEST}"
    ${EndIf}
  ${EndIf}
  ClearErrors
!macroend
