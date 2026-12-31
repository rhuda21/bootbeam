package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// LinuxUnattend holds the answers Bootbeam uses to install a Linux system
// unattended. Method "" (or "auto") picks a default from the image's distro.
// Empty fields use the defaults shown in the dashboard.
type LinuxUnattend struct {
	On       bool     `json:"on"`
	Method   string   `json:"method,omitempty"` // autoinstall | cloud-init | preseed | kickstart
	Hostname string   `json:"hostname,omitempty"`
	User     string   `json:"user,omitempty"`
	Password string   `json:"password,omitempty"`
	SSHKey   string   `json:"sshKey,omitempty"`
	Locale   string   `json:"locale,omitempty"`
	Keyboard string   `json:"keyboard,omitempty"`
	TimeZone string   `json:"timeZone,omitempty"`
	Disk     string   `json:"disk,omitempty"`
	Mirror   string   `json:"mirror,omitempty"` // preseed package mirror
	Packages []string `json:"packages,omitempty"`
	Shutdown string   `json:"shutdown,omitempty"` // reboot | poweroff
}

var (
	linuxHostRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,62}$`)
	linuxUserRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,31}$`)
	linuxLocaleRe   = regexp.MustCompile(`^[A-Za-z0-9_.@-]{1,32}$`)
	linuxKeyboardRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)
	linuxTimeZoneRe = regexp.MustCompile(`^[A-Za-z0-9_+./-]{1,64}$`)
	linuxDiskRe     = regexp.MustCompile(`^(/dev/)?[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	linuxPackageRe  = regexp.MustCompile(`^[A-Za-z0-9@][A-Za-z0-9@+._-]{0,127}$`)
)

func linuxMethodName(la *LinuxUnattend, im *Image) string {
	if la == nil {
		return ""
	}
	m := strings.ToLower(strings.TrimSpace(la.Method))
	if m != "" && m != "auto" {
		return m
	}
	hint := ""
	if im != nil {
		hint = strings.ToLower(im.Distro + " " + im.detectedName() + " " + im.Kernel + " " + im.Args)
	}
	switch {
	case im != nil && (im.Kernel == casperKernel || strings.Contains(hint, "ubuntu") || strings.Contains(hint, "mint")):
		return "autoinstall"
	case (im != nil && strings.Contains(im.Args, "inst.repo=")) ||
		(strings.Contains(hint, "installer") &&
			(strings.Contains(hint, "fedora") || strings.Contains(hint, "rhel") ||
				strings.Contains(hint, "red hat") || strings.Contains(hint, "centos") ||
				strings.Contains(hint, "alma") || strings.Contains(hint, "rocky") ||
				strings.Contains(hint, "oracle linux"))):
		return "kickstart"
	case strings.Contains(hint, "debian installer"):
		return "preseed"
	default:
		return "cloud-init"
	}
}

// linuxAutoMethod is the install method actually used by a booting image, or
// "" when automatic installation is off.
func linuxAutoMethod(im *Image) string {
	if im == nil || im.Mode != "linux" || noLinuxAuto(im) != "" || im.LinuxAuto == nil || !im.LinuxAuto.On {
		return ""
	}
	return linuxMethodName(im.LinuxAuto, im)
}

func linuxHost(la *LinuxUnattend) string {
	if s := strings.TrimSpace(la.Hostname); s != "" {
		return s
	}
	return "bootbeam"
}

func linuxUser(la *LinuxUnattend) string {
	if s := strings.TrimSpace(la.User); s != "" {
		return s
	}
	return "bootbeam"
}

func linuxLocale(la *LinuxUnattend) string {
	if s := strings.TrimSpace(la.Locale); s != "" {
		return s
	}
	return "en_US.UTF-8"
}

func linuxKeyboard(la *LinuxUnattend) string {
	if s := strings.TrimSpace(la.Keyboard); s != "" {
		return s
	}
	return "us"
}

func linuxTimeZone(la *LinuxUnattend) string {
	if s := strings.TrimSpace(la.TimeZone); s != "" {
		return s
	}
	return "UTC"
}

func linuxDiskPath(la *LinuxUnattend) string {
	s := strings.TrimSpace(la.Disk)
	if s == "" {
		return "/dev/sda"
	}
	if !strings.HasPrefix(s, "/dev/") {
		s = "/dev/" + s
	}
	return s
}

func linuxDiskName(la *LinuxUnattend) string {
	return strings.TrimPrefix(linuxDiskPath(la), "/dev/")
}

func linuxSSHKeys(la *LinuxUnattend) []string {
	var keys []string
	for _, line := range strings.Split(strings.ReplaceAll(la.SSHKey, "\r\n", "\n"), "\n") {
		if k := strings.TrimSpace(line); k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

func linuxPackages(la *LinuxUnattend) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range la.Packages {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// validateLinuxUnattend cleans the submitted settings and rejects values that
// could break or inject into the generated answer file.
func validateLinuxUnattend(im *Image, la *LinuxUnattend) error {
	la.Method = strings.ToLower(strings.TrimSpace(la.Method))
	if la.Method == "auto" {
		la.Method = ""
	}
	switch la.Method {
	case "", "autoinstall", "cloud-init", "preseed", "kickstart":
	default:
		return errors.New("unknown Linux automatic install method")
	}
	la.Hostname = strings.TrimSpace(la.Hostname)
	la.User = strings.TrimSpace(la.User)
	la.SSHKey = strings.TrimSpace(la.SSHKey)
	la.Locale = strings.TrimSpace(la.Locale)
	la.Keyboard = strings.TrimSpace(la.Keyboard)
	la.TimeZone = strings.TrimSpace(la.TimeZone)
	la.Disk = strings.TrimSpace(la.Disk)
	la.Mirror = strings.TrimSpace(la.Mirror)
	la.Shutdown = strings.ToLower(strings.TrimSpace(la.Shutdown))

	if la.On && im != nil && im.Mode != "linux" {
		return errors.New("automatic Linux install only works for Linux images")
	}
	if la.On && im != nil {
		if why := noLinuxAuto(im); why != "" {
			return errors.New(why)
		}
	}
	if la.Hostname != "" && !linuxHostRe.MatchString(la.Hostname) {
		return errors.New("the hostname may only contain letters, numbers, dots and dashes")
	}
	if la.User != "" && !linuxUserRe.MatchString(la.User) {
		return errors.New("the user name must start with a letter or underscore and contain only letters, numbers, _ and -")
	}
	if la.Locale != "" && !linuxLocaleRe.MatchString(la.Locale) {
		return errors.New("the locale must look like en_US.UTF-8")
	}
	if la.Keyboard != "" && !linuxKeyboardRe.MatchString(la.Keyboard) {
		return errors.New("the keyboard layout must look like us")
	}
	if la.TimeZone != "" && !linuxTimeZoneRe.MatchString(la.TimeZone) {
		return errors.New("the time zone must look like UTC or Europe/Berlin")
	}
	if la.Disk != "" && !linuxDiskRe.MatchString(la.Disk) {
		return errors.New("the disk must look like /dev/sda or /dev/nvme0n1")
	}
	if la.Shutdown != "" && la.Shutdown != "reboot" && la.Shutdown != "poweroff" {
		return errors.New("after installing, choose reboot or poweroff")
	}
	if len(la.Password) > 512 {
		return errors.New("the password is too long")
	}
	for _, r := range la.Password {
		if r < 0x20 || r == 0x7f {
			return errors.New("the password cannot contain control characters or new lines")
		}
	}
	if la.Mirror != "" {
		u, err := url.Parse(la.Mirror)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("the package mirror must be an http:// or https:// address")
		}
		if strings.ContainsAny(la.Mirror, " \t\r\n") {
			return errors.New("the package mirror cannot contain spaces")
		}
	}
	if len(la.SSHKey) > 4096 {
		return errors.New("the SSH public key is too long")
	}
	for _, k := range linuxSSHKeys(la) {
		for _, r := range k {
			if r < 0x20 || r > 0x7e {
				return errors.New("the SSH public key must be printable ASCII (one key per line)")
			}
		}
	}
	var pkgs []string
	seen := map[string]bool{}
	for _, p := range la.Packages {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !linuxPackageRe.MatchString(p) {
			return fmt.Errorf("invalid package name %q", p)
		}
		if !seen[p] {
			seen[p] = true
			pkgs = append(pkgs, p)
		}
	}
	if len(pkgs) > 64 {
		return errors.New("too many extra packages (maximum 64)")
	}
	la.Packages = pkgs

	if la.On {
		method := linuxMethodName(la, im)
		keys := linuxSSHKeys(la)
		if la.Password == "" && !(method == "cloud-init" && len(keys) > 0) {
			if method == "autoinstall" {
				return errors.New("Ubuntu autoinstall needs a password for the account")
			}
			return errors.New("set a password or an SSH public key for the automatic Linux install")
		}
	}
	return nil
}

// linuxAutoArgs returns the kernel arguments that tell a Linux installer to
// fetch and run Bootbeam's generated answer file.
func linuxAutoArgs(im *Image, base string) string {
	method := linuxAutoMethod(im)
	if method == "" {
		return ""
	}
	seed := strings.TrimRight(base, "/") + "/auto/" + im.ID + "/"
	switch method {
	case "autoinstall":
		return "autoinstall ds=nocloud-net;s=" + seed + " cloud-config-url=/dev/null"
	case "cloud-init":
		return "ds=nocloud-net;s=" + seed
	case "preseed":
		return "auto=true priority=critical preseed/url=" + seed + "preseed.cfg"
	case "kickstart":
		if im.sanDisk {
			return "inst.ks=" + seed + "ks.cfg?disk=iscsi"
		}
		return "inst.ks=" + seed + "ks.cfg"
	}
	return ""
}

// insertLinuxArgs adds the automatic-install arguments before the "---" that
// separates kernel/initramfs options from init arguments.
func insertLinuxArgs(args, extra string) string {
	if extra == "" {
		return args
	}
	if i := strings.Index(args, " ---"); i >= 0 {
		return args[:i] + " " + extra + args[i:]
	}
	if strings.TrimSpace(args) == "" {
		return extra
	}
	return args + " " + extra
}

// hAuto serves the generated Linux answer files to an installing computer.
// Like the ISO and Windows answer files, this endpoint is reachable on the
// boot network without the dashboard token.
func (a *App) hAuto(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/auto/")
	i := strings.IndexByte(rest, '/')
	if i < 0 {
		http.NotFound(w, r)
		return
	}
	id, name := rest[:i], rest[i+1:]
	im, _ := a.findImage(id)
	if im == nil || im.LinuxAuto == nil || !im.LinuxAuto.On {
		http.NotFound(w, r)
		return
	}
	method := linuxAutoMethod(im)
	var body string
	switch {
	case name == "user-data" && (method == "autoinstall" || method == "cloud-init"):
		if method == "autoinstall" {
			body = renderAutoinstall(im)
		} else {
			body = renderCloudInit(im)
		}
	case name == "meta-data" && (method == "autoinstall" || method == "cloud-init"):
		body = renderLinuxMetaData(im)
	case name == "preseed.cfg" && method == "preseed":
		body = renderPreseed(im)
	case name == "ks.cfg" && method == "kickstart":
		if r.URL.Query().Get("disk") == "iscsi" {
			im = withSANDisk(im)
		}
		body = renderKickstart(im)
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprint(w, body)
}

func yamlQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func ksQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func linuxPasswordHash(im *Image, la *LinuxUnattend) string {
	return sha512Crypt(la.Password, cryptSalt(im.ID, la.Password))
}

// renderAutoinstall is the Ubuntu autoinstall user-data file. Subiquity
// accepts an autoinstall document delivered as cloud-init NoCloud user-data.
func renderAutoinstall(im *Image) string {
	la := im.LinuxAuto
	host, user := linuxHost(la), linuxUser(la)
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	b.WriteString("autoinstall:\n")
	b.WriteString("  version: 1\n")
	fmt.Fprintf(&b, "  locale: %s\n", yamlQuote(linuxLocale(la)))
	b.WriteString("  keyboard:\n")
	fmt.Fprintf(&b, "    layout: %s\n", yamlQuote(linuxKeyboard(la)))
	fmt.Fprintf(&b, "  timezone: %s\n", yamlQuote(linuxTimeZone(la)))
	b.WriteString("  refresh-installer:\n    update: false\n")
	b.WriteString("  identity:\n")
	fmt.Fprintf(&b, "    realname: %s\n", yamlQuote(user))
	fmt.Fprintf(&b, "    hostname: %s\n", yamlQuote(host))
	fmt.Fprintf(&b, "    username: %s\n", yamlQuote(user))
	fmt.Fprintf(&b, "    password: %s\n", yamlQuote(linuxPasswordHash(im, la)))
	b.WriteString("  ssh:\n    install-server: true\n    allow-pw: true\n")
	if keys := linuxSSHKeys(la); len(keys) > 0 {
		b.WriteString("    authorized-keys:\n")
		for _, k := range keys {
			fmt.Fprintf(&b, "      - %s\n", yamlQuote(k))
		}
	}
	b.WriteString("  storage:\n    layout:\n      name: direct\n")
	if strings.TrimSpace(la.Disk) != "" {
		b.WriteString("      match:\n")
		fmt.Fprintf(&b, "        path: %s\n", yamlQuote(linuxDiskPath(la)))
	}
	if pkgs := linuxPackages(la); len(pkgs) > 0 {
		b.WriteString("  packages:\n")
		for _, p := range pkgs {
			fmt.Fprintf(&b, "    - %s\n", yamlQuote(p))
		}
	}
	shutdown := la.Shutdown
	if shutdown == "" {
		shutdown = "reboot"
	}
	fmt.Fprintf(&b, "  shutdown: %s\n", shutdown)
	return b.String()
}

// renderCloudInit is a plain cloud-config user-data file for the NoCloud
// network data source.
func renderCloudInit(im *Image) string {
	la := im.LinuxAuto
	host, user := linuxHost(la), linuxUser(la)
	keys := linuxSSHKeys(la)
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	fmt.Fprintf(&b, "hostname: %s\n", yamlQuote(host))
	fmt.Fprintf(&b, "timezone: %s\n", yamlQuote(linuxTimeZone(la)))
	fmt.Fprintf(&b, "locale: %s\n", yamlQuote(linuxLocale(la)))
	b.WriteString("keyboard:\n")
	fmt.Fprintf(&b, "  layout: %s\n", yamlQuote(linuxKeyboard(la)))
	b.WriteString("manage_etc_hosts: true\n")
	b.WriteString("users:\n")
	fmt.Fprintf(&b, "  - name: %s\n", yamlQuote(user))
	fmt.Fprintf(&b, "    gecos: %s\n", yamlQuote(user))
	b.WriteString("    groups: [sudo, adm]\n")
	b.WriteString("    shell: /bin/bash\n")
	if la.Password != "" {
		b.WriteString("    lock_passwd: false\n")
		fmt.Fprintf(&b, "    passwd: %s\n", yamlQuote(linuxPasswordHash(im, la)))
	} else {
		b.WriteString("    lock_passwd: true\n")
	}
	if len(keys) > 0 {
		b.WriteString("    ssh_authorized_keys:\n")
		for _, k := range keys {
			fmt.Fprintf(&b, "      - %s\n", yamlQuote(k))
		}
	}
	b.WriteString("ssh_pwauth: true\n")
	if pkgs := linuxPackages(la); len(pkgs) > 0 {
		b.WriteString("packages:\n")
		for _, p := range pkgs {
			fmt.Fprintf(&b, "  - %s\n", yamlQuote(p))
		}
	}
	return b.String()
}

func renderLinuxMetaData(im *Image) string {
	la := im.LinuxAuto
	var b strings.Builder
	fmt.Fprintf(&b, "instance-id: %s\n", yamlQuote("bootbeam-"+im.ID))
	fmt.Fprintf(&b, "local-hostname: %s\n", yamlQuote(linuxHost(la)))
	return b.String()
}

func splitLocale(loc string) (lang, country string) {
	base := loc
	if i := strings.IndexAny(base, ".@"); i >= 0 {
		base = base[:i]
	}
	parts := strings.SplitN(base, "_", 2)
	lang = parts[0]
	country = "US"
	if len(parts) == 2 && parts[1] != "" {
		country = parts[1]
	}
	if lang == "" {
		lang = "en"
	}
	if country == "" {
		country = "US"
	}
	return lang, country
}

func renderPreseed(im *Image) string {
	la := im.LinuxAuto
	host, user := linuxHost(la), linuxUser(la)
	loc := linuxLocale(la)
	lang, country := splitLocale(loc)
	layout := linuxKeyboard(la)
	tz := linuxTimeZone(la)
	disk := linuxDiskPath(la)

	mirror := strings.TrimSpace(la.Mirror)
	if mirror == "" {
		mirror = "http://deb.debian.org/debian"
	}
	mu, err := url.Parse(mirror)
	mhost, mdir := "deb.debian.org", "/debian"
	if err == nil && mu.Host != "" {
		mhost = mu.Host
		if mu.Path != "" {
			mdir = mu.Path
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "#### Bootbeam preseed for %s\n", oneLine(im.Name))
	fmt.Fprintf(&b, "d-i debian-installer/language string %s\n", lang)
	fmt.Fprintf(&b, "d-i debian-installer/country string %s\n", country)
	fmt.Fprintf(&b, "d-i debian-installer/locale string %s\n", loc)
	fmt.Fprintf(&b, "d-i localechooser/supported-locales multiselect %s\n", loc)
	b.WriteString("d-i console-setup/ask_detect boolean false\n")
	fmt.Fprintf(&b, "d-i console-setup/layoutcode string %s\n", layout)
	fmt.Fprintf(&b, "d-i keyboard-configuration/xkb-keymap select %s\n", layout)
	fmt.Fprintf(&b, "d-i keyboard-configuration/layoutcode string %s\n", layout)
	b.WriteString("d-i netcfg/choose_interface select auto\n")
	b.WriteString("d-i netcfg/dhcp_timeout string 60\n")
	fmt.Fprintf(&b, "d-i netcfg/get_hostname string %s\n", host)
	fmt.Fprintf(&b, "d-i netcfg/hostname string %s\n", host)
	b.WriteString("d-i mirror/country string manual\n")
	fmt.Fprintf(&b, "d-i mirror/http/hostname string %s\n", mhost)
	fmt.Fprintf(&b, "d-i mirror/http/directory string %s\n", mdir)
	b.WriteString("d-i mirror/http/proxy string\n")
	b.WriteString("d-i mirror/suite string stable\n")
	b.WriteString("d-i passwd/root-login boolean false\n")
	b.WriteString("d-i passwd/make-user boolean true\n")
	fmt.Fprintf(&b, "d-i passwd/user-fullname string %s\n", user)
	fmt.Fprintf(&b, "d-i passwd/username string %s\n", user)
	fmt.Fprintf(&b, "d-i passwd/user-password password %s\n", la.Password)
	fmt.Fprintf(&b, "d-i passwd/user-password-again password %s\n", la.Password)
	b.WriteString("d-i user-setup/allow-password-weak boolean true\n")
	b.WriteString("d-i user-setup/encrypt-home boolean false\n")
	b.WriteString("d-i clock-setup/utc boolean true\n")
	fmt.Fprintf(&b, "d-i time/zone string %s\n", tz)
	b.WriteString("d-i clock-setup/ntp boolean true\n")
	b.WriteString("d-i partman-auto/method string regular\n")
	fmt.Fprintf(&b, "d-i partman-auto/disk string %s\n", disk)
	b.WriteString("d-i partman-auto/choose_recipe select atomic\n")
	b.WriteString("d-i partman-partitioning/confirm_write_new_label boolean true\n")
	b.WriteString("d-i partman/choose_partition select finish\n")
	b.WriteString("d-i partman/confirm boolean true\n")
	b.WriteString("d-i partman/confirm_nooverwrite boolean true\n")
	b.WriteString("d-i grub-installer/only_debian boolean true\n")
	b.WriteString("d-i grub-installer/with_other_os boolean true\n")
	fmt.Fprintf(&b, "d-i grub-installer/bootdev string %s\n", disk)
	b.WriteString("tasksel tasksel/first multiselect standard, ssh-server\n")
	extra := []string{"sudo"}
	seen := map[string]bool{"sudo": true}
	for _, p := range linuxPackages(la) {
		if !seen[p] {
			seen[p] = true
			extra = append(extra, p)
		}
	}
	fmt.Fprintf(&b, "d-i pkgsel/include string %s\n", strings.Join(extra, " "))
	b.WriteString("d-i pkgsel/upgrade select none\n")
	b.WriteString("d-i pkgsel/update-policy select none\n")
	b.WriteString("d-i pkgsel/install-recommends boolean true\n")
	b.WriteString("popularity-contest popularity-contest/participate boolean false\n")
	if la.Shutdown == "poweroff" {
		b.WriteString("d-i debian-installer/exit/poweroff boolean true\n")
	}
	b.WriteString("d-i finish-install/reboot_in_progress note\n")
	if keys := linuxSSHKeys(la); len(keys) > 0 {
		cmds := []string{
			fmt.Sprintf("mkdir -p /target/home/%s/.ssh", user),
			fmt.Sprintf(": > /target/home/%s/.ssh/authorized_keys", user),
		}
		for _, k := range keys {
			cmds = append(cmds, fmt.Sprintf("echo %s >> /target/home/%s/.ssh/authorized_keys", shellQuote(k), user))
		}
		cmds = append(cmds,
			fmt.Sprintf("chmod 700 /target/home/%s/.ssh", user),
			fmt.Sprintf("chmod 600 /target/home/%s/.ssh/authorized_keys", user),
			fmt.Sprintf("chown -R 1000:1000 /target/home/%s/.ssh", user),
		)
		fmt.Fprintf(&b, "d-i preseed/late_command string %s\n", strings.Join(cmds, "; "))
	}
	return b.String()
}

func renderKickstart(im *Image) string {
	la := im.LinuxAuto
	host, user := linuxHost(la), linuxUser(la)
	pass := la.Password
	loc := linuxLocale(la)
	layout := linuxKeyboard(la)
	tz := linuxTimeZone(la)
	disk := linuxDiskName(la)

	var b strings.Builder
	fmt.Fprintf(&b, "# Bootbeam kickstart for %s\n", oneLine(im.Name))
	b.WriteString("install\n")
	b.WriteString("text\n")
	b.WriteString("eula --agreed\n")
	fmt.Fprintf(&b, "lang %s\n", loc)
	fmt.Fprintf(&b, "keyboard --vckeymap=%s --xlayouts=%s\n", ksQuote(layout), ksQuote(layout))
	fmt.Fprintf(&b, "timezone %s --isUtc\n", tz)
	fmt.Fprintf(&b, "network --bootproto=dhcp --hostname=%s --activate --onboot=yes\n", ksQuote(host))
	b.WriteString("rootpw --lock\n")
	fmt.Fprintf(&b, "user --name=%s --gecos=%s --plaintext --password=%s --groups=wheel --shell=/bin/bash\n", ksQuote(user), ksQuote(user), ksQuote(pass))
	for _, k := range linuxSSHKeys(la) {
		fmt.Fprintf(&b, "sshkey --username=%s %s\n", ksQuote(user), ksQuote(k))
	}
	if im.sanDisk {
		// The assigned virtual disk has no fixed name: it is sda only when the
		// computer has no disk of its own.
		b.WriteString(kickstartSANDisk)
	} else {
		fmt.Fprintf(&b, "ignoredisk --only-use=%s\n", disk)
		b.WriteString("zerombr\n")
		fmt.Fprintf(&b, "clearpart --all --initlabel --drives=%s\n", disk)
		b.WriteString("bootloader --location=mbr\n")
	}
	b.WriteString("autopart\n")
	b.WriteString("selinux --enforcing\n")
	b.WriteString("firewall --enabled --service=ssh\n")
	b.WriteString("services --enabled=sshd\n")
	b.WriteString("firstboot --disable\n")
	b.WriteString("%packages\n@core\n")
	extra := []string{"sudo", "openssh-server"}
	seen := map[string]bool{"sudo": true, "openssh-server": true}
	for _, p := range linuxPackages(la) {
		if !seen[p] {
			seen[p] = true
			extra = append(extra, p)
		}
	}
	for _, p := range extra {
		fmt.Fprintf(&b, "%s\n", p)
	}
	b.WriteString("%end\n")
	if la.Shutdown == "poweroff" {
		b.WriteString("poweroff\n")
	} else {
		b.WriteString("reboot\n")
	}
	return b.String()
}
