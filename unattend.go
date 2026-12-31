package main

import (
	"encoding/xml"
	"fmt"
	"strings"
)

// The answer-file names wimboot injects into X:\Windows\System32.
const (
	unattendBIOS = "unattend-bios.xml"
	unattendUEFI = "unattend-uefi.xml"
)

// unattended returns the answer files for an image, keyed by file name. Two
// files are needed because Setup wants a different partition layout on BIOS
// and UEFI machines; install.bat picks the one that matches the firmware.
// nil means the image keeps the normal Setup screens.
//
// dirs are the driver folders (inside WinPE) that Setup should search. With
// no answers saved but drivers selected, a drivers-only file is returned so
// Setup still shows its normal screens.
func unattendedFiles(im *Image, dirs []string) map[string]string {
	files := unattendedFilesAMD64(im, dirs)
	if im != nil && (im.Arch == "x86" || im.Arch == "arm64") {
		// Every component is tagged for one processor architecture; Windows
		// ignores components that do not match the media.
		for k, v := range files {
			files[k] = strings.ReplaceAll(v, `processorArchitecture="amd64"`, `processorArchitecture="`+im.Arch+`"`)
		}
	}
	return files
}

func unattendedFilesAMD64(im *Image, dirs []string) map[string]string {
	if im == nil || im.Mode != "wimboot" {
		return nil
	}
	if im.Unattend == nil || !im.Unattend.On {
		if len(dirs) == 0 {
			return nil
		}
		doc := driversOnlyUnattend(dirs)
		return map[string]string{unattendBIOS: doc, unattendUEFI: doc}
	}
	return map[string]string{
		unattendBIOS: renderUnattend(im, false, dirs),
		unattendUEFI: renderUnattend(im, true, dirs),
	}
}

// driverPaths writes the DriverPaths element Setup reads.
func driverPaths(dirs []string) string {
	var b strings.Builder
	b.WriteString("      <DriverPaths>\n")
	for i, d := range dirs {
		fmt.Fprintf(&b, "        <PathAndCredentials wcm:action=\"add\" wcm:keyValue=\"%d\"><Path>%s</Path></PathAndCredentials>\n", i+1, esc(d))
	}
	b.WriteString("      </DriverPaths>\n")
	return b.String()
}

// pnpComponents returns the windowsPE component and the offlineServicing
// settings pass that load the drivers into Setup and the installed Windows.
func pnpWinPE(dirs []string) string {
	if len(dirs) == 0 {
		return ""
	}
	return fmt.Sprintf("    <component name=\"Microsoft-Windows-PnpCustomizationsWinPE\" processorArchitecture=\"amd64\" publicKeyToken=\"31bf3856ad364e35\" language=\"neutral\" versionScope=\"nonSxS\" %s>\n%s    </component>\n", nsAttrs, driverPaths(dirs))
}

func pnpOffline(dirs []string) string {
	if len(dirs) == 0 {
		return ""
	}
	return fmt.Sprintf("  <settings pass=\"offlineServicing\">\n    <component name=\"Microsoft-Windows-PnpCustomizationsNonWinPE\" processorArchitecture=\"amd64\" publicKeyToken=\"31bf3856ad364e35\" language=\"neutral\" versionScope=\"nonSxS\" %s>\n%s    </component>\n  </settings>\n", nsAttrs, driverPaths(dirs))
}

func driversOnlyUnattend(dirs []string) string {
	return "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n<unattend xmlns=\"urn:schemas-microsoft-com:unattend\">\n  <settings pass=\"windowsPE\">\n" +
		pnpWinPE(dirs) + "  </settings>\n" + pnpOffline(dirs) + "</unattend>\n"
}

// renderUnattend writes a complete unattend.xml.
func renderUnattend(im *Image, uefi bool, dirs []string) string {
	u := im.Unattend
	locale := strings.TrimSpace(u.Locale)
	if locale == "" {
		locale = "en-US"
	}
	tz := strings.TrimSpace(u.TimeZone)
	if tz == "" {
		tz = "UTC"
	}
	uiLang, keyboard := u.uiLanguage, u.keyboard
	if uiLang == "" {
		uiLang = locale
	}
	if keyboard == "" {
		keyboard = locale
	}
	// The same answers are needed twice: for Setup itself, and for the region
	// and keyboard pages Windows shows on its first start.
	international := fmt.Sprintf("      <InputLocale>%s</InputLocale>\n      <SystemLocale>%s</SystemLocale>\n      <UILanguage>%s</UILanguage>\n      <UserLocale>%s</UserLocale>\n",
		esc(keyboard), esc(locale), esc(uiLang), esc(locale))
	comp := strings.TrimSpace(u.Computer)
	user := strings.TrimSpace(u.User)
	pass := u.Password
	win7 := strings.TrimSpace(u.Version) == "7"

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>` + "\n")
	b.WriteString(`<unattend xmlns="urn:schemas-microsoft-com:unattend">` + "\n")

	// ---- windowsPE: language, disk layout, edition and key ----
	b.WriteString("  <settings pass=\"windowsPE\">\n")
	fmt.Fprintf(&b, "    <component name=\"Microsoft-Windows-International-Core-WinPE\" processorArchitecture=\"amd64\" publicKeyToken=\"31bf3856ad364e35\" language=\"neutral\" versionScope=\"nonSxS\" %s>\n", nsAttrs)
	fmt.Fprintf(&b, "      <SetupUILanguage><UILanguage>%s</UILanguage><WillShowUI>OnError</WillShowUI></SetupUILanguage>\n", esc(uiLang))
	b.WriteString(international)
	b.WriteString("    </component>\n")
	b.WriteString(pnpWinPE(dirs))

	fmt.Fprintf(&b, "    <component name=\"Microsoft-Windows-Setup\" processorArchitecture=\"amd64\" publicKeyToken=\"31bf3856ad364e35\" language=\"neutral\" versionScope=\"nonSxS\" %s>\n", nsAttrs)
	if u.Wipe {
		b.WriteString(diskConfig(uefi, win7))
	}
	if u.Wipe || u.Index > 0 {
		b.WriteString(imageInstall(uefi, u.Wipe, u.Index))
	}
	b.WriteString("      <UserData>\n")
	b.WriteString("        <AcceptEula>true</AcceptEula>\n")
	b.WriteString("        <FullName>Bootbeam</FullName>\n")
	b.WriteString("        <Organization>Bootbeam</Organization>\n")
	if k := strings.TrimSpace(u.ProductKey); k != "" {
		fmt.Fprintf(&b, "        <ProductKey><Key>%s</Key><WillShowUI>OnError</WillShowUI></ProductKey>\n", esc(k))
	}
	b.WriteString("      </UserData>\n")
	b.WriteString("    </component>\n")
	b.WriteString("  </settings>\n")
	b.WriteString(pnpOffline(dirs))

	// ---- specialize: computer name and time zone ----
	b.WriteString("  <settings pass=\"specialize\">\n")
	fmt.Fprintf(&b, "    <component name=\"Microsoft-Windows-Shell-Setup\" processorArchitecture=\"amd64\" publicKeyToken=\"31bf3856ad364e35\" language=\"neutral\" versionScope=\"nonSxS\" %s>\n", nsAttrs)
	if comp != "" {
		fmt.Fprintf(&b, "      <ComputerName>%s</ComputerName>\n", esc(comp))
	}
	fmt.Fprintf(&b, "      <TimeZone>%s</TimeZone>\n", esc(tz))
	b.WriteString("    </component>\n")
	b.WriteString("  </settings>\n")

	// ---- oobeSystem: skip the out-of-box screens, create the account ----
	b.WriteString("  <settings pass=\"oobeSystem\">\n")
	fmt.Fprintf(&b, "    <component name=\"Microsoft-Windows-International-Core\" processorArchitecture=\"amd64\" publicKeyToken=\"31bf3856ad364e35\" language=\"neutral\" versionScope=\"nonSxS\" %s>\n%s    </component>\n", nsAttrs, international)
	fmt.Fprintf(&b, "    <component name=\"Microsoft-Windows-Shell-Setup\" processorArchitecture=\"amd64\" publicKeyToken=\"31bf3856ad364e35\" language=\"neutral\" versionScope=\"nonSxS\" %s>\n", nsAttrs)
	b.WriteString("      <OOBE>\n")
	b.WriteString("        <HideEULAPage>true</HideEULAPage>\n")
	b.WriteString("        <NetworkLocation>Work</NetworkLocation>\n")
	b.WriteString("        <ProtectYourPC>3</ProtectYourPC>\n")
	if win7 {
		// Windows 7 requires these to skip its setup wizard. Windows 10 and
		// later removed them, and reject an answer file that still has them.
		b.WriteString("        <SkipMachineOOBE>true</SkipMachineOOBE>\n")
		b.WriteString("        <SkipUserOOBE>true</SkipUserOOBE>\n")
	} else {
		b.WriteString("        <HideOEMRegistrationScreen>true</HideOEMRegistrationScreen>\n")
		b.WriteString("        <HideOnlineAccountScreens>true</HideOnlineAccountScreens>\n")
		b.WriteString("        <HideWirelessSetupInOOBE>true</HideWirelessSetupInOOBE>\n")
	}
	b.WriteString("      </OOBE>\n")
	if user != "" {
		b.WriteString("      <UserAccounts>\n")
		b.WriteString("        <LocalAccounts>\n")
		b.WriteString("          <LocalAccount wcm:action=\"add\">\n")
		fmt.Fprintf(&b, "            <Name>%s</Name>\n", esc(user))
		fmt.Fprintf(&b, "            <DisplayName>%s</DisplayName>\n", esc(user))
		b.WriteString("            <Group>Administrators</Group>\n")
		fmt.Fprintf(&b, "            <Password><Value>%s</Value><PlainText>true</PlainText></Password>\n", esc(pass))
		b.WriteString("          </LocalAccount>\n")
		b.WriteString("        </LocalAccounts>\n")
		b.WriteString("      </UserAccounts>\n")
		if pass != "" {
			b.WriteString("      <AutoLogon>\n")
			fmt.Fprintf(&b, "        <Username>%s</Username>\n", esc(user))
			fmt.Fprintf(&b, "        <Password><Value>%s</Value><PlainText>true</PlainText></Password>\n", esc(pass))
			b.WriteString("        <Enabled>true</Enabled>\n")
			b.WriteString("        <LogonCount>1</LogonCount>\n")
			b.WriteString("      </AutoLogon>\n")
		}
	}
	b.WriteString("    </component>\n")
	b.WriteString("  </settings>\n")
	b.WriteString("</unattend>\n")
	return b.String()
}

const nsAttrs = `xmlns:wcm="http://schemas.microsoft.com/WMIConfig/2002/State" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"`

// diskConfig wipes disk 0 and lays out the partitions Setup should use.
func diskConfig(uefi, win7 bool) string {
	var b strings.Builder
	b.WriteString("      <DiskConfiguration>\n")
	b.WriteString("        <Disk wcm:action=\"add\">\n")
	b.WriteString("          <DiskID>0</DiskID>\n")
	b.WriteString("          <WillWipeDisk>true</WillWipeDisk>\n")
	b.WriteString("          <CreatePartitions>\n")
	if uefi {
		b.WriteString("            <CreatePartition wcm:action=\"add\"><Order>1</Order><Type>EFI</Type><Size>100</Size></CreatePartition>\n")
		msr := 16
		if win7 {
			msr = 128
		}
		fmt.Fprintf(&b, "            <CreatePartition wcm:action=\"add\"><Order>2</Order><Type>MSR</Type><Size>%d</Size></CreatePartition>\n", msr)
		b.WriteString("            <CreatePartition wcm:action=\"add\"><Order>3</Order><Type>Primary</Type><Extend>true</Extend></CreatePartition>\n")
	} else {
		b.WriteString("            <CreatePartition wcm:action=\"add\"><Order>1</Order><Type>Primary</Type><Extend>true</Extend></CreatePartition>\n")
	}
	b.WriteString("          </CreatePartitions>\n")
	b.WriteString("          <ModifyPartitions>\n")
	if uefi {
		b.WriteString("            <ModifyPartition wcm:action=\"add\"><Order>1</Order><PartitionID>1</PartitionID><Format>FAT32</Format><Label>System</Label></ModifyPartition>\n")
		b.WriteString("            <ModifyPartition wcm:action=\"add\"><Order>2</Order><PartitionID>3</PartitionID><Format>NTFS</Format><Label>Windows</Label><Letter>C</Letter></ModifyPartition>\n")
	} else {
		b.WriteString("            <ModifyPartition wcm:action=\"add\"><Order>1</Order><PartitionID>1</PartitionID><Format>NTFS</Format><Label>Windows</Label><Letter>C</Letter><Active>true</Active></ModifyPartition>\n")
	}
	b.WriteString("          </ModifyPartitions>\n")
	b.WriteString("        </Disk>\n")
	b.WriteString("        <WillShowUI>OnError</WillShowUI>\n")
	b.WriteString("      </DiskConfiguration>\n")
	return b.String()
}

// imageInstall picks the edition and the partition to install to.
func imageInstall(uefi, wipe bool, index int) string {
	var b strings.Builder
	b.WriteString("      <ImageInstall>\n")
	b.WriteString("        <OSImage>\n")
	if index > 0 {
		b.WriteString("          <InstallFrom>\n")
		b.WriteString("            <MetaData wcm:action=\"add\"><Key>/IMAGE/INDEX</Key><Value>")
		fmt.Fprintf(&b, "%d", index)
		b.WriteString("</Value></MetaData>\n")
		b.WriteString("          </InstallFrom>\n")
	}
	if wipe {
		part := 1
		if uefi {
			part = 3
		}
		fmt.Fprintf(&b, "          <InstallTo><DiskID>0</DiskID><PartitionID>%d</PartitionID></InstallTo>\n", part)
	} else {
		b.WriteString("          <InstallToAvailablePartition>true</InstallToAvailablePartition>\n")
	}
	b.WriteString("          <WillShowUI>OnError</WillShowUI>\n")
	b.WriteString("        </OSImage>\n")
	b.WriteString("      </ImageInstall>\n")
	return b.String()
}

func esc(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}
