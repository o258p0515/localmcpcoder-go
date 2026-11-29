package tunnel

import (
	"context"
	"bytes"
	"io"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)
type Config struct { Host string; Port int; Provider string; TSHostname string; TSMode string; TSTag string; Verify bool }
type Provider interface { Name()string; Start(context.Context,Config,string)(string,func()error,error) }
func Select(name string)(Provider,error){switch name{case "none","":return none{},nil;case "cloudflare":return Cloudflare{},nil;case "tailscale":return Tailscale{},nil;default:return nil,fmt.Errorf("unknown tunnel provider %q",name)}}
type none struct{}
func(none)Name()string{return "none"}
func(none)Start(_ context.Context,_ Config,addr string)(string,func()error,error){return "http://"+addr,func()error{return nil},nil}
type Tailscale struct{}
func(Tailscale)Name()string{return "tailscale"}
type TailscaleInfo struct {
	PublicURL   string
	TailscaleIP string
	KernelTUN   bool
	Socket      string
}

func (t Tailscale) Start(ctx context.Context, c Config, addr string) (string, func() error, error) {
	info, stop, err := t.StartWithInfo(ctx, c, addr)
	if err != nil {
		return "", nil, err
	}
	return info.PublicURL, stop, nil
}

func (Tailscale) StartWithInfo(ctx context.Context, c Config, addr string) (info TailscaleInfo, stop func() error, retErr error) {
	if strings.TrimSpace(os.Getenv("TS_TRUST_CREDS")) != "" {
		tags := configuredTSTags(c.TSTag)
		if e := ensureTailscalePolicyTags(ctx, tags); e != nil {
			return TailscaleInfo{}, nil, fmt.Errorf("prepare Tailscale policy tags: %w", e)
		}
	}
	bin, e := resolveTailscaleBinary("tailscale", "TAILSCALE_BIN")
	if e != nil {
		return TailscaleInfo{}, nil, e
	}
	if c.TSHostname == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "localmcpcoder"
		}
		c.TSHostname = "mcp-" + host
	}
	if c.TSMode == "" {
		c.TSMode = "funnel"
	}
	if c.TSMode != "funnel" && c.TSMode != "serve" && c.TSMode != "up" {
		return TailscaleInfo{}, nil, fmt.Errorf("--ts-mode must be funnel, serve, or up")
	}
	port := c.Port
	if port == 0 {
		port = 8787
	}
	socket := ""
	var daemon *exec.Cmd
	tempDir := ""
	startedDaemon := false
	useSudo := false
	useKernelTUN := runtime.GOOS == "windows"

	var daemonDone chan error
	cleanup := func() {
		if daemon != nil && daemon.Process != nil {
			if useSudo {
				_ = exec.Command("sudo", "-n", "kill", "-TERM", fmt.Sprint(daemon.Process.Pid)).Run()
			} else {
				_ = daemon.Process.Signal(os.Interrupt)
			}
			if daemonDone != nil {
				select {
				case <-daemonDone:
				case <-time.After(3 * time.Second):
					if useSudo {
						_ = exec.Command("sudo", "-n", "kill", "-KILL", fmt.Sprint(daemon.Process.Pid)).Run()
					} else {
						_ = daemon.Process.Kill()
					}
					select {
					case <-daemonDone:
					case <-time.After(2 * time.Second):
					}
				}
			}
		}
		if tempDir != "" {
			if rmErr := os.RemoveAll(tempDir); rmErr != nil && useSudo {
				_ = exec.Command("sudo", "-n", "rm", "-rf", tempDir).Run()
			}
		}
	}
	defer func() {
		if retErr != nil {
			cleanup()
		}
	}()

	buildCmd := func(cctx context.Context, args ...string) *exec.Cmd {
		if socket != "" {
			args = append([]string{"--socket=" + socket}, args...)
		}
		var cmd *exec.Cmd
		if useSudo {
			sudoArgs := append([]string{"-n", bin}, args...)
			if cctx != nil {
				cmd = exec.CommandContext(cctx, "sudo", sudoArgs...)
			} else {
				cmd = exec.Command("sudo", sudoArgs...)
			}
		} else {
			if cctx != nil {
				cmd = exec.CommandContext(cctx, bin, args...)
			} else {
				cmd = exec.Command(bin, args...)
			}
		}
		cmd.Env = scrub(os.Environ())
		return cmd
	}
	command := func(args ...string) *exec.Cmd { return buildCmd(ctx, args...) }
	stopCommand := func(args ...string) (*exec.Cmd, context.CancelFunc) {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		return buildCmd(sctx, args...), scancel
	}

	if statusOut, e := command("status").CombinedOutput(); e != nil && !strings.Contains(strings.ToLower(string(statusOut)), "logged out") {
		if runtime.GOOS == "windows" {
			_ = exec.CommandContext(ctx, "sc", "start", "Tailscale").Run()
			ready := false
			lastStatusError := "not attempted"
			deadline := time.NewTimer(30 * time.Second)
			tick := time.NewTicker(500 * time.Millisecond)
			for !ready {
				select {
				case <-ctx.Done():
					tick.Stop()
					deadline.Stop()
					return TailscaleInfo{}, nil, ctx.Err()
				case <-deadline.C:
					tick.Stop()
					return TailscaleInfo{}, nil, fmt.Errorf("Tailscale service did not become ready within 30 seconds; last status error: %s", lastStatusError)
				case <-tick.C:
					statusOutput, er := command("status").CombinedOutput()
					if er == nil || strings.Contains(strings.ToLower(string(statusOutput)), "logged out") {
						ready = true
					} else {
						lastStatusError = strings.TrimSpace(string(statusOutput))
						if lastStatusError == "" {
							lastStatusError = er.Error()
						}
					}
				}
			}
			tick.Stop()
			deadline.Stop()
		} else if runtime.GOOS != "linux" {
			return TailscaleInfo{}, nil, fmt.Errorf("Tailscale daemon is not running; on non-Linux systems install and start Tailscale first: %w", e)
		} else {
			if os.Getenv("TS_AUTHKEY") == "" && os.Getenv("TS_TRUST_CREDS") == "" {
				return TailscaleInfo{}, nil, fmt.Errorf("Tailscale daemon is not running; set TS_AUTHKEY or TS_TRUST_CREDS")
			}
			daemonBin, er := resolveTailscaleBinary("tailscaled", "TAILSCALED_BIN")
			if er != nil {
				return TailscaleInfo{}, nil, er
			}
			tempDir, er = os.MkdirTemp("", "localmcpcoder-tailscale-")
			if er != nil {
				return TailscaleInfo{}, nil, er
			}
			socket = filepath.Join(tempDir, "tailscaled.sock")
			tunMode := "userspace-networking"
			if _, tunErr := os.Stat("/dev/net/tun"); tunErr == nil {
				if os.Geteuid() == 0 {
					tunMode = "tailscale0"
					useKernelTUN = true
				} else if sudoBin, sErr := exec.LookPath("sudo"); sErr == nil {
					chkCtx, chkCancel := context.WithTimeout(ctx, 3*time.Second)
					if exec.CommandContext(chkCtx, sudoBin, "-n", "true").Run() == nil {
						tunMode = "tailscale0"
						useKernelTUN = true
						useSudo = true
					}
					chkCancel()
				}
			}
			startDaemon := func(mode string, sudo bool) (bool, string, error) {
				daemonArgs := []string{"--tun=" + mode, "--state=mem:", "--socket=" + socket}
				// Intentionally do NOT bind daemon lifecycle to ctx so graceful shutdown
				// can finish active workspace sync transfers before stopTailscale() logs out.
				if sudo {
					daemon = exec.Command("sudo", append([]string{"-n", daemonBin}, daemonArgs...)...)
				} else {
					daemon = exec.Command(daemonBin, daemonArgs...)
				}
				daemon.Stdout = os.Stderr
				daemon.Stderr = os.Stderr
				daemon.Env = scrub(os.Environ())
				if er := daemon.Start(); er != nil {
					return false, "", fmt.Errorf("start tailscaled (%s): %w", mode, er)
				}
				daemonDone = make(chan error, 1)
				go func(d *exec.Cmd, ch chan error) { ch <- d.Wait() }(daemon, daemonDone)
				startedDaemon = true
				ready := false
				lastStatusError := "not attempted"
				deadline := time.NewTimer(30 * time.Second)
				tick := time.NewTicker(250 * time.Millisecond)
				defer tick.Stop()
				defer deadline.Stop()
				for !ready {
					select {
					case <-ctx.Done():
						return false, lastStatusError, ctx.Err()
					case waitErr := <-daemonDone:
						daemon = nil
						startedDaemon = false
						return false, lastStatusError, fmt.Errorf("tailscaled (%s) exited early: %v", mode, waitErr)
					case <-deadline.C:
						return false, lastStatusError, fmt.Errorf("tailscaled did not become ready within 30 seconds; last tailscale status error: %s", lastStatusError)
					case <-tick.C:
						statusOutput, er := command("status").CombinedOutput()
						if er == nil || strings.Contains(strings.ToLower(string(statusOutput)), "logged out") {
							ready = true
						} else {
							lastStatusError = strings.TrimSpace(string(statusOutput))
							if lastStatusError == "" {
								lastStatusError = er.Error()
							}
						}
					}
				}
				return true, "", nil
			}
			if _, _, startErr := startDaemon(tunMode, useSudo); startErr != nil {
				if tunMode == "tailscale0" && ctx.Err() == nil {
					fmt.Fprintf(os.Stderr, "[tailscale] kernel TUN startup failed (%v); falling back to userspace-networking\n", startErr)
					cleanup()
					useKernelTUN = false
					useSudo = false
					tempDir, er = os.MkdirTemp("", "localmcpcoder-tailscale-")
					if er != nil {
						return TailscaleInfo{}, nil, er
					}
					socket = filepath.Join(tempDir, "tailscaled.sock")
					if _, _, fbErr := startDaemon("userspace-networking", false); fbErr != nil {
						return TailscaleInfo{}, nil, fbErr
					}
				} else {
					return TailscaleInfo{}, nil, startErr
				}
			}
		}
	} else {
		// System Tailscale daemon is already running.
		useKernelTUN = true
	}

	statusJSON := func() (string, string, error) {
		out, er := command("status", "--json").Output()
		var status struct {
			Self struct {
				DNSName      string   `json:"DNSName"`
				TailscaleIPs []string `json:"TailscaleIPs"`
			} `json:"Self"`
		}
		if decodeErr := json.Unmarshal(out, &status); decodeErr != nil {
			if er != nil {
				return "", "", fmt.Errorf("tailscale status --json failed: %s: %w", strings.TrimSpace(string(out)), er)
			}
			return "", "", decodeErr
		}
		tsIP := ""
		for _, raw := range status.Self.TailscaleIPs {
			ip := net.ParseIP(strings.TrimSpace(raw))
			if ip == nil {
				continue
			}
			if ip4 := ip.To4(); ip4 != nil && ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
				tsIP = ip4.String()
				break
			}
		}
		return strings.TrimSuffix(status.Self.DNSName, "."), tsIP, nil
	}

	host, tsIP, er := statusJSON()
	if er != nil {
		return TailscaleInfo{}, nil, er
	}
	wasConnected := host != ""
	if host == "" {
		key, ke := tailscaleAuthKey(ctx)
		if ke != nil {
			return TailscaleInfo{}, nil, ke
		}
		args := []string{"up", "--auth-key=" + key, "--hostname=" + c.TSHostname, "--accept-dns=false"}
		if os.Getenv("TS_TRUST_CREDS") != "" {
			tags := configuredTSTags(c.TSTag)
			if len(tags) == 0 {
				return TailscaleInfo{}, nil, fmt.Errorf("no Tailscale tag configured; use --ts-tag tag:<name>")
			}
			args = append(args, "--advertise-tags="+strings.Join(tags, ","))
		}
		upCtx, cancelUp := context.WithTimeout(ctx, 60*time.Second)
		upOut, upErr := buildCmd(upCtx, args...).CombinedOutput()
		cancelUp()
		if upErr != nil {
			return TailscaleInfo{}, nil, fmt.Errorf("tailscale up failed: %s: %w", strings.TrimSpace(string(upOut)), upErr)
		}
		host, tsIP, er = statusJSON()
		if er != nil {
			return TailscaleInfo{}, nil, er
		}
	}
	if wasConnected && strings.TrimSpace(os.Getenv("TS_TRUST_CREDS")) != "" {
		tags := configuredTSTags(c.TSTag)
		if er = command("set", "--advertise-tags="+strings.Join(tags, ",")).Run(); er != nil {
			return TailscaleInfo{}, nil, fmt.Errorf("update existing Tailscale node tags: %w", er)
		}
	}
	if host == "" {
		return TailscaleInfo{}, nil, fmt.Errorf("Tailscale status did not include Self.DNSName")
	}
	if c.TSMode != "up" {
		help, helpErr := command(c.TSMode, "--help").CombinedOutput()
		if helpErr != nil && !strings.Contains(string(help), "--bg") {
			return TailscaleInfo{}, nil, fmt.Errorf("installed Tailscale %s command does not expose --bg; check `tailscale %s --help`", c.TSMode, c.TSMode)
		}
		if !strings.Contains(string(help), "--bg") {
			return TailscaleInfo{}, nil, fmt.Errorf("tailscale %s --help does not advertise --bg; refusing to guess CLI flags", c.TSMode)
		}
		serveCtx, cancelServe := context.WithTimeout(ctx, 20*time.Second)
		serveOut, serveErr := buildCmd(serveCtx, c.TSMode, "--bg", fmt.Sprint(port)).CombinedOutput()
		cancelServe()
		if serveErr != nil {
			return TailscaleInfo{}, nil, fmt.Errorf("tailscale %s failed; verify Funnel/Serve and HTTPS policy: %s: %w", c.TSMode, strings.TrimSpace(string(serveOut)), serveErr)
		}
	}
	public := "https://" + host
	if c.TSMode == "funnel" {
		if er = waitReady(ctx, public); er != nil {
			cmd, cancel := stopCommand("funnel", "reset"); _ = cmd.Run(); cancel()
			return TailscaleInfo{}, nil, er
		}
	}
	stop = func() error {
		var e error
		if c.TSMode == "funnel" {
			cmd, cancel := stopCommand("funnel", "reset"); e = cmd.Run(); cancel()
		} else if c.TSMode == "serve" {
			cmd, cancel := stopCommand("serve", "reset"); e = cmd.Run(); cancel()
		}
		if startedDaemon {
			cmd, cancel := stopCommand("logout"); _ = cmd.Run(); cancel()
			cleanup()
		}
		return e
	}
	return TailscaleInfo{
		PublicURL:   public,
		TailscaleIP: tsIP,
		KernelTUN:   useKernelTUN,
		Socket:      socket,
	}, stop, nil
}
func resolveTailscaleBinary(name,override string)(string,error){const version="1.104.7";if runtime.GOOS=="windows"{if p:=os.Getenv(override);p!=""{return Resolve(name,DownloadSpec{EnvOverride:override})};if p,e:=exec.LookPath(name);e==nil{return p,nil};pf:=os.Getenv("ProgramFiles");if pf==""{pf=`C:\Program Files`};std:=filepath.Join(pf,"Tailscale",name+".exe");if executable(std){return std,nil};if name=="tailscale"{msiArch:=runtime.GOARCH;if msiArch=="386"{msiArch="x86"};if msiArch!="amd64"&&msiArch!="arm64"&&msiArch!="x86"{return "",fmt.Errorf("Tailscale Windows MSI does not support %s",runtime.GOARCH)};msiURL:=fmt.Sprintf("https://pkgs.tailscale.com/stable/tailscale-setup-%s-%s.msi",version,msiArch);msiPath,er:=Resolve("tailscale-setup-"+msiArch+".msi",DownloadSpec{URL:msiURL,Version:version});if er!=nil{return "",er};if out,er:=exec.Command("msiexec","/i",msiPath,"/quiet","/norestart").CombinedOutput();er!=nil{return "",fmt.Errorf("install Tailscale MSI: %s: %w",strings.TrimSpace(string(out)),er)};if p,e:=exec.LookPath(name);e==nil{return p,nil};if executable(std){return std,nil}};return "",fmt.Errorf("%s not found; install Tailscale on this platform",name)};if runtime.GOOS!="linux"{if p:=os.Getenv(override);p!=""{return Resolve(name,DownloadSpec{EnvOverride:override})};if p,e:=exec.LookPath(name);e==nil{return p,nil};return "",fmt.Errorf("%s not found; install Tailscale on this platform",name)};arch:=runtime.GOARCH;if arch!="amd64"&&arch!="arm64"{return "",fmt.Errorf("Tailscale static runtime download does not support Linux %s",arch)};url:=fmt.Sprintf("https://pkgs.tailscale.com/stable/tailscale_%s_%s.tgz",version,arch);return Resolve(name,DownloadSpec{URL:url,Version:version,Archive:"tgz",EnvOverride:override})}
func waitReady(ctx context.Context,url string)error{deadline:=time.NewTimer(60*time.Second);defer deadline.Stop();tick:=time.NewTicker(time.Second);defer tick.Stop();for{reqCtx,cancel:=context.WithTimeout(ctx,2*time.Second);req,_:=http.NewRequestWithContext(reqCtx,"GET",url+"/health",nil);resp,e:=http.DefaultClient.Do(req);cancel();if e==nil{resp.Body.Close();if resp.StatusCode==200{return nil}};select{case <-ctx.Done():return ctx.Err();case <-deadline.C:return fmt.Errorf("public endpoint did not become ready within 60 seconds");case <-tick.C:}}}

// tailscaleAuthKey returns the configured credential. The Tailscale CLI natively
// exchanges tskey-client OAuth credentials for a short-lived auth key.
func tailscaleAuthKey(ctx context.Context) (string, error) {
	_ = ctx
	if key := strings.TrimSpace(os.Getenv("TS_AUTHKEY")); key != "" { return key, nil }
	credential := strings.TrimSpace(os.Getenv("TS_TRUST_CREDS"))
	if !strings.HasPrefix(credential, "tskey-client-") { return "", fmt.Errorf("TS_TRUST_CREDS must have form tskey-client-<client-id>-<secret>") }
	clientID,secret,ok:=strings.Cut(strings.TrimPrefix(credential,"tskey-client-"),"-");if !ok||clientID==""||secret==""{return "",fmt.Errorf("TS_TRUST_CREDS has an invalid client credential format")};return credential,nil
}

func configuredTSTags(value string) []string {
 if strings.TrimSpace(value)=="" { value=os.Getenv("TS_TAG") }
 if strings.TrimSpace(value)=="" { value=os.Getenv("TS_TAGS") }
 if strings.TrimSpace(value)=="" { value="tag:localmcpcoder" }
 raw:=strings.FieldsFunc(value,func(r rune)bool{return r==','||r==' '||r=='\n'||r=='\t'})
 seen:=map[string]bool{}; out:=make([]string,0,len(raw))
 for _,tag:=range raw { tag=strings.TrimSpace(tag); if tag=="" {continue}; if !strings.HasPrefix(tag,"tag:"){tag="tag:"+tag}; if !seen[tag]{seen[tag]=true;out=append(out,tag)} }
 return out
}

func ensureTailscalePolicyTags(ctx context.Context,tags []string) error {
 credentialRaw:=os.Getenv("TS_TRUST_CREDS")
 credential:=strings.TrimSpace(credentialRaw)
 fmt.Fprintf(os.Stderr,"[tailscale] TS_TRUST_CREDS diagnostics: set=%t raw_length=%d trimmed_length=%d surrounding_whitespace=%t prefix_ok=%t\n",credentialRaw!="",len(credentialRaw),len(credential),credentialRaw!=credential,strings.HasPrefix(credential,"tskey-client-"))
 if !strings.HasPrefix(credential,"tskey-client-"){return fmt.Errorf("TS_TRUST_CREDS must have form tskey-client-<client-id>-<secret>")}
 clientID,secret,ok:=strings.Cut(strings.TrimPrefix(credential,"tskey-client-"),"-")
 if !ok||clientID==""||secret==""{return fmt.Errorf("TS_TRUST_CREDS has an invalid client credential format")}
 if strings.ContainsAny(clientID+secret,"\r\n\t "){return fmt.Errorf("TS_TRUST_CREDS client ID or secret contains whitespace")}
 fmt.Fprintf(os.Stderr,"[tailscale] TS_TRUST_CREDS format: client_id_present=true client_id=%s credential_present=true credential_length=%d; credential value redacted\n",clientID,len(credential))
 fmt.Fprintf(os.Stderr,"[tailscale] Validating OAuth credential with Tailscale API; scopes are evaluated after authentication.\n")
 // Tailscale uses the complete tskey-client-... string as the OAuth client secret.
 form:=url.Values{"client_id":{clientID},"client_secret":{credential}}
 reqCtx,cancel:=context.WithTimeout(ctx,20*time.Second);defer cancel()
 client:=&http.Client{Timeout:20*time.Second}
 tokenReq,err:=http.NewRequestWithContext(reqCtx,http.MethodPost,"https://api.tailscale.com/api/v2/oauth/token",strings.NewReader(form.Encode()));if err!=nil{return err}
 tokenReq.Header.Set("Content-Type","application/x-www-form-urlencoded")
 tokenResp,err:=client.Do(tokenReq);if err!=nil{return fmt.Errorf("request OAuth token: %w",err)};defer tokenResp.Body.Close()
 if tokenResp.StatusCode<200||tokenResp.StatusCode>=300 {
  detail,_:=io.ReadAll(io.LimitReader(tokenResp.Body,4096))
  fmt.Fprintf(os.Stderr,"[tailscale] OAuth credential validation: FAILED (HTTP %d); response=%s\n",tokenResp.StatusCode,strings.TrimSpace(string(detail)))
  return fmt.Errorf("Tailscale OAuth token endpoint returned HTTP %d: %s",tokenResp.StatusCode,strings.TrimSpace(string(detail)))
 }
 fmt.Fprintf(os.Stderr,"[tailscale] OAuth credential validation: SUCCESS (HTTP %d); access token issued\n",tokenResp.StatusCode)
 var tokenData map[string]json.RawMessage
 if err=json.NewDecoder(io.LimitReader(tokenResp.Body,1<<20)).Decode(&tokenData);err!=nil{return fmt.Errorf("decode OAuth token response: %w",err)}
 var accessToken string
 if raw:=tokenData["access_token"];len(raw)>0{_ = json.Unmarshal(raw,&accessToken)}
 if accessToken==""{return fmt.Errorf("OAuth response did not contain access_token")}
 apiURL:="https://api.tailscale.com/api/v2/tailnet/-/acl"
 getReq,err:=http.NewRequestWithContext(reqCtx,http.MethodGet,apiURL,nil);if err!=nil{return err}
 getReq.Header.Set("Authorization","Bearer "+accessToken);getReq.Header.Set("Accept","application/json")
 getResp,err:=client.Do(getReq);if err!=nil{return fmt.Errorf("read tailnet policy: %w",err)}
 body,readErr:=io.ReadAll(io.LimitReader(getResp.Body,4<<20));getResp.Body.Close()
 if readErr!=nil{return readErr};if getResp.StatusCode!=http.StatusOK{fmt.Fprintf(os.Stderr,"[tailscale] Tailnet policy read: FAILED (HTTP %d)\n",getResp.StatusCode);return fmt.Errorf("read tailnet policy returned HTTP %d; verify policy_file read access",getResp.StatusCode)}
 fmt.Fprintf(os.Stderr,"[tailscale] Tailnet policy read: SUCCESS (HTTP %d)\n",getResp.StatusCode)
 var policy map[string]json.RawMessage
 if err=json.Unmarshal(body,&policy);err!=nil{return fmt.Errorf("parse tailnet policy JSON: %w",err)}
 var owners map[string]json.RawMessage
 if raw,exists:=policy["tagOwners"];exists{if err=json.Unmarshal(raw,&owners);err!=nil||owners==nil{return fmt.Errorf("tailnet policy tagOwners is not a JSON object")}}else{owners=map[string]json.RawMessage{}}
 changed:=false
 for _,tag:=range tags{
  var tagOwners []string
  if raw,exists:=owners[tag];exists{
   if err=json.Unmarshal(raw,&tagOwners);err!=nil{return fmt.Errorf("tagOwners entry %q is not a string array",tag)}
  }
  foundAdmin:=false
  for _,owner:=range tagOwners{if owner=="autogroup:admin"{foundAdmin=true;break}}
  if !foundAdmin{tagOwners=append(tagOwners,"autogroup:admin");ownerJSON,_:=json.Marshal(tagOwners);owners[tag]=ownerJSON;changed=true}
 }
 if !changed{fmt.Fprintf(os.Stderr,"[tailscale] Tailnet policy already contains requested tagOwners; no update required\n");return nil}
 ownersJSON,err:=json.Marshal(owners);if err!=nil{return err};policy["tagOwners"]=ownersJSON
 updated,err:=json.MarshalIndent(policy,"","  ");if err!=nil{return err}
 etag:=getResp.Header.Get("ETag");if etag==""{return fmt.Errorf("tailnet policy response did not include ETag; refusing unsafe overwrite")}
 postReq,err:=http.NewRequestWithContext(reqCtx,http.MethodPost,apiURL,bytes.NewReader(updated));if err!=nil{return err}
 postReq.Header.Set("Authorization","Bearer "+accessToken);postReq.Header.Set("Content-Type","application/json");postReq.Header.Set("If-Match",etag)
 postResp,err:=client.Do(postReq);if err!=nil{return fmt.Errorf("write tailnet policy: %w",err)};defer postResp.Body.Close()
 if postResp.StatusCode==http.StatusPreconditionFailed{return fmt.Errorf("tailnet policy changed concurrently (HTTP 412); restart to retry safely")}
 if postResp.StatusCode<200||postResp.StatusCode>=300{fmt.Fprintf(os.Stderr,"[tailscale] Tailnet policy update: FAILED (HTTP %d)\n",postResp.StatusCode);return fmt.Errorf("write tailnet policy returned HTTP %d; verify policy_file write access",postResp.StatusCode)}
 fmt.Fprintf(os.Stderr,"[tailscale] Tailnet policy update: SUCCESS (HTTP %d)\n",postResp.StatusCode)
 return nil
}
