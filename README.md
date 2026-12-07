# PicoMountSSH

Windows application (Go, native Win32, a single x64 exe) that mounts a folder from an SSH/SFTP server as a drive letter. It can start at boot, before logon, and show a notification-area icon.

Licensed under the [MIT License](LICENSE), an OSI-approved license.

Aplicație Windows (Go, Win32 nativ, un singur exe x64) care montează un folder de pe un server SSH/SFTP ca literă de drive. Poate porni la boot-ul PC-ului, înainte de logon, și poate arăta o iconiță în tray.

## Cum funcționează

```
PicoMountSSH.exe (serviciu Windows, LocalSystem, Automatic)
   └─ WinFsp (driver de sistem de fișiere, semnat)  →  drive Z: "Local Disk"
        └─ SFTP peste SSH (golang.org/x/crypto/ssh + pkg/sftp)  →  PicoSSH :3322
```

- **WinFsp + SFTP.** Drive-ul apare ca disc local (tip fix, nu „Network location”). Fișierele rămân pe server, în folderul ales. Drepturile le verifică serverul, ca utilizatorul cu care te-ai autentificat.
- **Serviciu Windows, nu task la logon.** Un mount WinFsp creat de un serviciu LocalSystem se face în namespace-ul global, deci drive-ul e vizibil pentru toți utilizatorii și există înainte de logon. Un task la logon ar monta per sesiune și abia după logon. Serviciul are recovery: restart după 10s / 30s / 60s.
- **Reconectare.** La pornire, serviciul încearcă să se conecteze din nou (5s → 60s) până când NAS-ul răspunde, apoi montează drive-ul. Dacă rețeaua cade, operațiile primesc eroare I/O până la reconectare, iar fișierele deschise se redeschid automat pe conexiunea nouă. Un keepalive SSH rulează la fiecare 15s.

## De ce NU apare în Disk Management

Disk Management afișează doar **discuri** (dispozitive bloc: disk.sys peste un driver de stocare) și volumele de pe ele. Un sistem de fișiere virtual (WinFsp, Dokan, `net use`, redirector SMB) creează un volum fără disc dedesubt. Prin urmare nu apare acolo, chiar dacă Explorer îl arată ca „Local Disk”.

Ce ar face un drive să apară în Disk Management, și cu ce cost:

| Variantă | Apare în Disk Mgmt | Ce trebuie | Problema |
|---|---|---|---|
| **WinFsp + SFTP** (aleasă) | Nu | WinFsp (MSI, driver semnat) | — |
| iSCSI LUN Synology prin tunel SSH (`-L 3260`) + inițiatorul iSCSI din Windows | Da, ca disc fizic | SAN Manager pe NAS, fără driver terț | E un volum-bloc NTFS, **nu** folderul `ebz`; un singur PC la un moment dat |
| VHDX atașat (`AttachVirtualDisk`, virtdisk.dll) | Da | Admin, fără driver terț | Conținutul stă într-un singur fișier `.vhdx`; fișierul trebuie să fie local/SMB, nu SFTP |
| Driver storport (WinSpd) + imagine FAT generată din folder | Da | Driver kernel cu semnare neclară (proiect oprit din 2021) | Foarte complex, realist doar read-only |

## Cerințe

- Windows 10/11 x64 sau Windows Server 2012/2012 R2 x64
- **WinFsp** instalat: <https://winfsp.dev/rel/> (MSI standard, opțiunea „Core” e suficientă). Fără WinFsp, aplicația salvează setările, dar serviciul așteaptă și nu montează nimic.
- Drepturi de administrator (exe-ul cere UAC `highestAvailable`)

## Utilizare

1. Instalează WinFsp.
2. Pornește `PicoMountSSH.exe` (cere UAC).
3. Completează host, port, utilizator și parola (sau alege **Private key** și un fișier cheie), plus folderul remote și litera de drive.
4. **Test connection**: se conectează, verifică host key-ul și listează folderul. Dacă host key-ul nu e fixat sau s-a schimbat, ți se cere confirmarea.
5. **Save & Apply**:
   - salvează setările;
   - copiază exe-ul în `C:\Program Files\PicoMountSSH\`;
   - instalează sau actualizează serviciul `PicoMountSSH` (LocalSystem) și îl pornește. **Start with Windows** îl face Automatic; debifat, rămâne Manual.
   - cu **Tray icon at logon** bifat, înregistrează task-ul iconiței.
6. Drive-ul ales apare în câteva secunde. Cu **Start with Windows** bifat, se montează la fiecare boot.

Celelalte butoane: **Stop** (demontează), **Remove service** (dezinstalează serviciul; setările rămân), **Open log**.

## Iconița din tray

Cu **Tray icon at logon** bifat, **Save & Apply** creează task-ul `PicoMountSSH Tray` (Task Scheduler, la logon, „highest privileges”), deci iconița pornește la fiecare logon fără cerere UAC. Închiderea ferestrei (X) lasă iconița pornită.

- Click dreapta: starea (de ex. „Z: mounted”), **Open Z:**, **Mount (start)**, **Unmount (stop)**, **Settings ...**, **Open log**, **Exit (keep Z: mounted)**, **Unmount and exit**.
- Dublu click: deschide Z: în Explorer.
- Afișează o notificare când discul se montează sau dispare.
- **Exit** închide doar iconița; montarea o face serviciul, care rulează în continuare. **Remove service** șterge și task-ul iconiței.

## Cum rulează

Serviciul `PicoMountSSH` (LocalSystem) pornește procesul `PicoMountSSH.exe mount`, care ține discul montat. Bucla de montare WinFsp nu poate rula chiar în procesul serviciului, pentru că acolo se demontează imediat. Serviciul repornește procesul de montare dacă acesta se oprește.

## Unde sunt datele

- Setări: `C:\ProgramData\PicoMountSSH\settings.ini`. ACL-ul permite acces doar pentru SYSTEM și Administrators.
- Parola, cheia privată și passphrase-ul sunt criptate cu **DPAPI, scope de mașină** (`CRYPTPROTECT_LOCAL_MACHINE`). Este necesar ca serviciul LocalSystem să poată decripta ce a salvat un administrator. Consecință: orice proces care rulează ca administrator pe acest PC le poate decripta. Protecția față de utilizatorii fără drepturi de admin o asigură ACL-ul folderului.
- Cheia privată este **importată** (criptată) în setări la Save. Serviciul nu depinde de fișierul din profilul tău.
- Log: `C:\ProgramData\PicoMountSSH\picomountssh.log` (rotit la 5 MB).

## Build

```bat
build-windows-x64.bat
```

Scriptul:

- folosește `GOTOOLCHAIN=go1.26.3` și `CGO_ENABLED=0` (cgofuse are mod fără cgo pe Windows);
- generează resursele (iconiță, manifest `highestAvailable`, versiune) cu `go-winres`;
- rulează `go vet` și compilează cu `-H windowsgui`;
- verifică header-ul PE (x64, GUI, versiune OS 6.x pentru Server 2012) și manifestul.

`tools/mkicon` desenează `icon.ico`. `generate-icon.bat` îl rulează doar dacă `icon.ico` lipsește.

Teste:

```bat
go test .
```

Testele pornesc un server SSH/SFTP local, în memorie, și verifică:

- operațiile pe fișiere;
- rename peste un fișier existent;
- reconectarea cu handle redeschis;
- host key pinning;
- DPAPI.

Cu `PICOMOUNT_NAS_ADDR=host:port` și `PICOMOUNT_NAS_HOSTKEY=SHA256:...`, un test verifică host key-ul acelui server, fără autentificare. Rulează testele dintr-o copie fără `rsrc.syso` sau dintr-un terminal elevat: manifestul `highestAvailable` legat în exe-ul de test cere elevare.

## Limitări cunoscute

- Nu apare în Disk Management (vezi tabelul de mai sus).
- Sistemul de fișiere este case-sensitive, ca pe Linux. Linkurile simbolice sunt afișate ca țintele lor.
- `chmod`/`chown` din Windows sunt ignorate; drepturile rămân cele de pe NAS.
- Spațiul liber afișat vine din `statvfs@openssh.com` dacă serverul îl suportă. Altfel se afișează valori nominale.
- `$RECYCLE.BIN` nu este expus. Explorer șterge definitiv, ca pe un drive de rețea. SFTP nu poate păstra proprietarul și atributele Hidden/System pe care le verifică coșul de gunoi, iar Windows raporta coșul ca fiind corupt.

## Licență

[MIT License](LICENSE). Codul și scripturile de build sunt ale acestui proiect. La rulare ai nevoie de [WinFsp](https://winfsp.dev/), care are licență proprie și nu este inclus în exe.
