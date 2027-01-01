DESKBRIDGE
Share a signed-in Windows desktop (screen, mouse, keyboard, sound) with
another PC on the same network. No Windows account password is involved.

INSTALLING
Run Deskbridge-Setup.exe on each PC. The same file works on both; it
carries the programs for Arm and x64 PCs and installs the right ones.

  - Windows SmartScreen may warn about an unknown publisher (the setup
    program is not code-signed): choose "More info" > "Run anyway".
  - Approve the administrator prompt.
  - Tick what this PC should be:
      Server   the PC you want to control. Setup installs a Windows
               service that starts with the PC and works at the lock
               screen, and shows the computer name, IP address and
               password to connect with. It also adds a Windows
               Firewall rule ("Deskbridge server") for private and
               work networks, checks that the rule is really there,
               and says so. If the PC's network is set to Public,
               setup says that too: either tick "Also allow
               connections while on a public network" (a second rule
               that lets in only PCs on the same network) or set the
               network to Private in Windows.
      Client   the PC you sit at. Setup adds Deskbridge to the Start
               menu.
    A PC can be both.
  - Click Install.

Everything goes in C:\Program Files\Deskbridge.

To update, use the Update button (see UPDATING below), or run a newer
Deskbridge-Setup.exe and click Install again. Either way the password
and the client's settings are kept.

To remove it, use Settings > Apps > Installed apps > Deskbridge, or run
setup again and click Uninstall.

To change the password, edit deskbridge-password.txt in
C:\Program Files\Deskbridge as an administrator, then restart the PC.

The version number is shown in setup's title and in each program's
Properties > Details. The bottom of the client's left pane shows the
client's version and the version of the server it is connected to.

INTERNET
  Normally the client reaches a PC by its own address, which only works
  on the same network. With a relay, a saved connection also works from
  anywhere, and no port has to be opened on any router: the server and
  the client both connect out to the relay, which passes the session
  between them. It is the same encrypted, password-checked connection
  either way; the relay cannot see inside it.

  The relay is how the two PCs meet. From 1.14.0 they then try to talk
  directly, which is quicker (see "THE DIRECT CONNECTION" below); where
  that is not possible the session goes on through the relay.

  1. Set up the relay, once. It is a small container that runs on
     Azure Container Apps.

     The quick way: on the project's GitHub page, click the "Deploy to
     Azure" button. Choose a
     subscription, a resource group and a region, click Review + create
     and then Create. When it has finished, open Outputs on the
     deployment and copy relayCode.

     Or by hand: paste these commands into Azure Cloud Shell (the >_
     button at portal.azure.com, Bash):

       RG=deskbridge
       LOC=canadacentral
       KEY=$(openssl rand -hex 24)
       az provider register --namespace Microsoft.App --wait
       az group create --name $RG --location $LOC
       az containerapp env create --name deskbridge-env \
         --resource-group $RG --location $LOC --logs-destination none
       FQDN=$(az containerapp create --name deskbridge-relay \
         --resource-group $RG --environment deskbridge-env \
         --image ghcr.io/davidkozera/deskbridge-relay:latest \
         --target-port 8080 --ingress external \
         --min-replicas 1 --max-replicas 1 --cpu 0.25 --memory 0.5Gi \
         --secrets relay-key=$KEY \
         --env-vars DESKBRIDGE_RELAY_KEY=secretref:relay-key \
         --query properties.configuration.ingress.fqdn --output tsv)
       echo "Relay code:  https://$FQDN#$KEY"

     The last line prints your relay code. Keep it somewhere safe: it
     is the only copy of the key. Opening the https address in a
     browser should show a line beginning "Deskbridge relay".

     - Exactly one copy must run (--max-replicas 1), or the two ends
       can land on different copies and never meet.
     - If a command objects to --logs-destination, leave that part out.
     - To move the relay to a newer version later:
         az containerapp update --name deskbridge-relay \
           --resource-group deskbridge \
           --image ghcr.io/davidkozera/deskbridge-relay:VERSION

  2. In the client, copy the relay code, then choose
     More > Internet access: use the relay code I copied.

  3. Connect once to each saved PC while on its network. The client
     tells it the relay's address and key, the PC connects out to the
     relay and stays connected, and the client remembers the ID it goes
     by there. That is all the setting up a server needs.

  Which PCs are ready (1.14.0-alpha.22). While a relay code is set,
  each card under "Your PCs" says, on a line below whether its PC is
  online (there from 1.14.0-alpha.23; in the corner before),
  "Relay ready" (in green) or "Relay not set up". Ready means step 3 is
  done for that PC on this client, so its connection will work away
  from its network. It does not say the PC is switched on. Not set up
  means: connect to it once while on its network. With no relay code
  set the cards say nothing about the relay.

  From then on, opening a saved connection tries the PC's own address
  first. If that has not answered within a second and a half, the relay
  is tried as well, and whichever answers is used (the PC's own address
  if both do). The connection card (click the signal bars at the end
  of the strip of tabs) says which: "Local network",
  "Internet (relay)" or "Internet (direct)". Checking and
  updating saved servers works through the relay in the same way.

  THE DIRECT CONNECTION
  Always through the relay, for one connection (1.14.0-alpha.16).
  Right-click a saved PC's tab, or its card under "Your PCs", and tick
  "Always connect through the internet relay". That connection is then
  made through the relay only: the PC's own address is not tried first,
  and no direct connection is looked for afterwards, so it stays
  "Internet (relay)" for as long as it is up. Other saved PCs are not
  affected. It is for a PC whose own address gets in the way: one that
  answers slowly or wrongly on the network you are on, or shares its
  address with something else there. Expect it to be slower than the
  PC's own address at home, since everything goes out to the relay and
  back. Untick it to go back to the usual order.
  Two things it needs: a relay code set in this client, and the client
  to have connected to that PC once by its own address after the relay
  was set up there (that is when it learns the PC's place at the
  relay). Until both are so, the tick is remembered but the PC is still
  reached by its own address, and the pane says so when you tick it. If
  the relay or the PC cannot be reached, the connection fails with a
  message saying so; it does not fall back to the PC's own address.
  The setting is kept in the exported connections file, in a column
  called "Always use relay".

  Better connections through the relay (1.14.0-alpha.17). A connection
  made through the relay starts as one stream of web traffic. That gets
  through from anywhere, but everything in it arrives in order or not
  at all, so one lost packet between you and the relay holds up
  everything behind it: sound stops because a piece of picture went
  missing, and a key press waits behind a screenful. A few seconds
  after such a connection is up, the client now looks for something
  better, in this order, and changes over to the first it can get with
  the picture staying up:

  1. Straight between the two PCs ("Internet (direct)"), as described
     below. Nothing has changed here.
  2. By way of the relay's UDP hop ("Internet (relay, UDP)"), if your
     relay has one (see "The UDP hop" below). For PCs whose routers
     will not let them reach each other directly: both send their
     packets out to the hop, which any router allows, and it hands
     each one's packets to the other. It is the long way round, but it
     is the same kind of connection as a direct one, so sound, typing
     and picture each go their own way and a lost packet delays only
     what it was part of.
  3. Through the relay itself, as four connections acting as one
     ("Internet (relay, with lanes)"): sound on one, the small urgent
     things (the pointer, "are you there?") on another, copy and paste
     on a third, and the picture on the main one. They still cross as
     web traffic, but they no longer wait for one another. This needs
     nothing new from the relay: any relay will do.

  Each is made with the password proved exactly as on any connection.
  If none can be made, the first connection carries on as before. A PC
  set to "Always connect through the internet relay" never takes the
  first: it goes by the hop if there is one, and with lanes otherwise.
  Both ends need this version; with an older server the client simply
  stays as it was.

  When the relay is restarted (1.14.0-alpha.17). Azure restarts the
  relay now and then: to update it, or to move it. Every connection
  through it is lost when that happens; what has changed is how quickly
  everything is back.
  - The relay, told to stop, first says goodbye on every connection.
    Both ends learn at once, where before they waited to notice that
    nothing was arriving. (This is the relay's doing, so it needs the
    relay itself moved to this version: see step 1 above for how.)
  - Each server goes back to the relay within a third of a second, then
    a second, two, three and five seconds later, and every five seconds
    for the first couple of minutes. Before, it waited two seconds,
    then four, eight and so on up to a minute, so a relay that took
    half a minute to come back could leave a PC unreachable for a
    minute more.
  - The client, reconnecting a tab that was across the internet, tries
    the relay at once. Before, it gave the PC's own address a second
    and a half on every attempt first.
  - The client was already reconnecting by itself and carrying on from
    the picture it had (1.14.0-alpha.12); that is unchanged, and is
    what makes a restart a pause of a few seconds and not a blank
    screen.
  "Save diagnostics" now has a section on the relay: its version, how
  long since it was last started, how much it has carried, whether its
  host has held it back for using more processor than it is allowed,
  and whether it has a UDP hop. Each server's record says how many
  times it has had to go back to the relay.

  The relay's own work (1.14.0-alpha.17). The relay passes what it is
  sent with less handling than before, and passes small things that
  arrive together (key presses, acknowledgements) on in one piece.
  Measured here, a session through it carries about 2,200 MB a second
  where it carried about 1,050; even the old figure is hundreds of
  times what a screen needs, so do not expect to see this. If "Save
  diagnostics" ever shows the relay being held back by its host while
  video plays, give it half a processor in place of a quarter:
      az containerapp update --name deskbridge-relay \
        --resource-group deskbridge --cpu 0.5 --memory 1.0Gi

  The relay keeps itself up to date (1.14.0-alpha.18). "Check for
  updates" now lists the internet relay, and its UDP hop if it has one,
  with the PCs, each with its version; the Update button counts the
  relay ("Update 2 PCs and the relay to ..."); and an update moves it
  along with everything else, last, so that PCs reached through it get
  theirs first. Connections through the relay drop for a few seconds as
  it changes over and come back by themselves.
  - The relay's version is also shown at the bottom left of the client's
    pane, on a line of its own below the client's and the server's
    (1.14.0-alpha.19), whenever a relay code is set. It is asked for
    when the client starts, at each check for updates, and whenever a
    connection through the relay is made.
  - How. A container cannot be updated like an installed program: Azure
    throws its disk away at every restart and starts what the image
    holds. So the relay does not install anything. Told to move to a
    version (by a client that holds its key), it fetches the relay of
    that version from the project's releases on GitHub, and uses it
    only if it is signed with the key every Deskbridge update is
    signed with, for exactly that version; if it is a version this one
    may move to (never an older one); and if, run by itself first, it
    starts and reports that version. Then the running relay becomes the
    new one, in the same container. Anything that fails a check is
    dropped and the relay carries on as it was. The hop is told by the
    relay and does the same.
  - Each time the relay or the hop starts (Azure restarts them now and
    then), it looks for the newest version of the channel its image
    was made for (Alpha, Beta or Mainline) and becomes that before it
    begins work. That is what keeps an update from being lost at the
    next restart; it also means a relay catches up by itself at a
    restart even if nobody clicked Update. If GitHub cannot be reached
    it starts as the version in its image. To have a relay stay the
    version its image holds, set DESKBRIDGE_RELAY_AUTOUPDATE=0 on its
    container; it can still be told to update from the client.
  - Azure's own pages go on showing the image the relay was deployed
    with. The client shows the version actually running.
  - Once, by hand. A relay from before this version cannot say its
    version or update itself: "Check for updates" says so. Move it to
    this version with the command in step 1 above (--image ...:VERSION);
    from then on it is looked after from the client.
  - Who can tell it to update: whoever holds the relay's key. All they
    can make it do is move to a version this project has signed, never
    back to an older one, so the worst a holder of the key can do with
    this is cause a few seconds' interruption.

  The UDP hop (1.14.0-alpha.17, optional). Azure Container Apps, where
  the relay runs, takes web traffic only, so the hop is a second small
  container that runs somewhere that takes UDP: Azure Container
  Instances. It is the relay program again, told to be a hop, with the
  relay's key. Without it everything works as described above, less
  way 2.
  - To add one: the second "Deploy to Azure" button on the project's
    GitHub page (the template is azuredeploy-udp.json). It asks for the
    relay's key, which is the part of your relay code after the #. Or,
    with the Azure CLI:
      az container create --resource-group deskbridge \
        --name deskbridge-hop \
        --image ghcr.io/davidkozera/deskbridge-relay:alpha \
        --cpu 0.5 --memory 0.5 --restart-policy Always \
        --ip-address Public --dns-name-label deskbridge-hop-CHANGE-ME \
        --ports 47700 --protocol UDP \
        --secure-environment-variables DESKBRIDGE_RELAY_KEY=YOUR-KEY \
        --environment-variables DESKBRIDGE_RELAY_UDP_LISTEN=47700
  - Then tell the relay where the hop is (the finished deployment shows
    the exact line under Outputs), and move the relay to this version
    if it is not on it yet:
      az containerapp update --name deskbridge-relay \
        --resource-group deskbridge \
        --image ghcr.io/davidkozera/deskbridge-relay:VERSION \
        --set-env-vars DESKBRIDGE_RELAY_UDP=NAME.REGION.azurecontainer.io:47700
    The relay tells each server as it connects; nothing is set on the
    PCs or in the client.
  - Who can use it. The hop passes packets only between two ends that
    have each shown the relay's key, and only to each other. It drops
    whatever comes from an address it does not know, and answers
    nothing except its own relay asking (with the key) which version it
    is, so it cannot be used to send anything to anyone else. It
    sees what a router between the two PCs would see: encrypted
    packets, and the internet addresses of both ends. It keeps nothing.
  - What it costs. It is a second container that is always on, billed
    by Azure for half a processor and half a gigabyte by the second;
    look up the current price for Container Instances in your region
    before deciding. Picture and sound pass through it, so heavy use
    also counts towards Azure's charge for data sent out.

  A few seconds after a connection through the relay is up, the client
  and the server (both 1.14.0 or newer) try to make a path straight to
  each other across the internet, without anything being set up on
  either router:

  - Each asks a public address-lookup ("STUN") server what its address
    is as seen from the internet. The ones used are Cloudflare's
    (stun.cloudflare.com) and, if that does not answer, Google's
    (stun.l.google.com). Such a server learns the PC's public internet
    address and nothing else: not what it is for, nor the other PC.
  - They tell each other their addresses through the relayed
    connection, and each sends to the other, which makes most home
    routers let the other's packets in.
  - If that works, a second connection is made over the direct path,
    with the password checked exactly as always, and the tab changes
    over to it with the picture staying up. The relayed connection is
    then closed. The connection card says "Internet (direct)".
  - If it does not work, nothing changes and nothing is said: the
    connection stays on the relay. Some networks do not allow it,
    mobile and office ones above all.

  The direct path is usually much the faster of the two: nothing in
  between has to pass every packet on, and it runs over UDP (as "QUIC",
  the same as modern web browsers use), which recovers from a lost
  packet sooner than the relay's path does.

  From 1.14.0-alpha.12 the direct path carries four streams side by
  side where there was one: the picture (and the keyboard and mouse,
  going the other way); sound; the small things that should never wait
  (the pointer, the "are you there?" that keeps the connection alive);
  and copy and paste, files above all. Each keeps its own order and
  none waits for another, so a lost packet of picture no longer makes
  the sound stutter, and a large file being copied no longer stands in
  the picture's way. Changing over from the relay to the direct path
  also no longer sends the screen again: it carries on from the picture
  you have. The local network and the relay still use one stream. "Save
  diagnostics" (see TROUBLESHOOTING) now records how many packets a
  direct path has sent and how many it lost.

  Speed: away from home, the limit is usually the upload speed of the
  remote PC's internet connection, which is far below a local network.
  The server measures what the connection carries and fits the picture
  to it: a large change is sent in pieces, top of the screen first,
  photographs are compressed a little harder, and video for motion
  starts sooner and at a bit rate the connection can take. The
  connection card shows what was measured: the speed and the round
  trip. The speed reads "As fast as a local network" while the
  connection has not been seen to hold anything up, as on a local
  network, where nothing changes. "Video for motion" makes the biggest
  difference on a slow connection; keep it ticked.

  - Only saved connections are set up this way, and each client needs
    the relay code. Every client should use the same one: a server
    follows whichever relay it was told about last.
  - More > Internet access: turn off stops this client using the relay,
    and can tell the connected PCs to stop as well.
  - The relay key decides who may use the relay. The PC's own password
    is still needed to connect to it.
  - A PC that is off or asleep is not connected to the relay and cannot
    be reached, here as on a local network.
  - Networks that only allow web traffic through a proxy server are not
    supported yet.
  - Versions before 1.11.0 do not keep the relay code or the IDs. If a
    client is moved back to one and forward again, paste the code and
    connect to each PC on its network again.

STEAM DECK
  deskbridge-steamos is a Deskbridge server for a Steam Deck running
  SteamOS 3.8. A Deskbridge client on a Windows PC connects to it like
  any other server and sees the Deck's screen, hears it, and works its
  keyboard and mouse, in Game mode and in Desktop mode.

  To install, on the Deck in Desktop mode:
    1. Download deskbridge-steamos from the project's Releases page.
    2. Open Konsole and run:
         chmod +x ~/Downloads/deskbridge-steamos
         ~/Downloads/deskbridge-steamos install
       It makes a strong password for the Deck and prints it, with the
       addresses to connect to. Type the password into the client
       once; the client can remember it.
  It installs into your home folder and runs as you, so SteamOS updates
  leave it alone, and it starts by itself whenever the Deck is on.

  Game mode works as it is.

  Desktop mode works both ways it can be set:
  - Wayland, the default since SteamOS 3.8. A program may not see the
    screen or work the keyboard and mouse there without leave, so the
    first time a client connects the Deck shows a question on its own
    screen: choose the screen to share and allow it. Until someone
    does, the client says it is waiting. The Deck is asked to remember
    the answer, and when it does it does not ask again; it may still
    ask again after a restart or a system update, which is the
    desktop's decision. The remote pointer is part of the picture here,
    so you see it as well as your own.
  - X11, chosen in Steam under Settings > System > Enable Developer
    Mode and then the desktop session setting under Developer. There
    is no question to answer, so this is the one to use if nobody will
    be at the Deck.

  If there is no picture, the client's pane says why. On the Deck,
    ~/.local/share/deskbridge/deskbridge-steamos status
  shows which mode it found, whether it may work the keyboard and
  mouse, and the end of its log.

  What is different from a Windows server:
  - Motion (a game, a film) is sent as video from 1.14.0, as a Windows
    server does, with the same even timing and sound kept in step
    (see "WATCHING VIDEO"). The Deck encodes it with ffmpeg, which
    SteamOS has: on the Deck's graphics hardware where that works
    (H.265 if the client can show it, otherwise H.264), and otherwise
    on its processor (H.264), which takes some of it away from the
    game. The client's pane says which is in use, and
    "deskbridge-steamos status" shows what the Deck found it could do.
    If ffmpeg is missing or nothing works, motion goes as changed
    tiles as before, and the log says why.
  - From 1.14.0-alpha.11 it does what a Windows server does to keep
    things small and quick (see "VIDEO FOR MOTION"): only the moving
    part of the screen becomes video, scrolling is sent as "shift what
    you have", pieces of screen the client has seen are not sent
    again, and a tab nobody is looking at goes to sleep (if no client
    is looking, the Deck stops reading its screen). It keeps the same
    record for "Save diagnostics" too.
  - From 1.14.0-alpha.14 it also looks at the screen again straight
    after a key or a click, shows the screen small and soft first over
    the internet, and packs text with zstd (see "Quicker to answer,
    and lighter" under "USING THE CLIENT").
  - In Desktop mode on Wayland, the desktop says which parts of the
    screen it redrew, and only those are fetched, so a still desktop
    costs the Deck very little. (Game mode and X11 do not say; there
    the whole screen is fetched each time, as before.)
  - Game mode's mouse: the Deck's pointer can only be told how far to
    move, so it is run into the top left corner now and then to be sure
    where it is. In a game drawn smaller than the screen, clicks land
    in the game's own coordinates and can be off.
  - If Steam is recording or streaming the game, Game mode's picture
    may not arrive: stop that and reconnect.
  - No copy and paste, no file transfer, no picking a display, no
    changing resolution, and the remote pointer is not drawn (you see
    your own).
  - Every connected client can use the keyboard and mouse; there is no
    Take control.
  - The Windows-only shortcuts (Ctrl+Alt+Del, Lock, Task Manager, Sign
    out) do nothing. Restart and Shut down work.
  - Updates: the client's Update button updates a Steam Deck along
    with the Windows PCs. The client fetches the Deck's own signed
    update and sends it; the Deck checks the signature, replaces its
    program and restarts, which drops its connection for a few seconds.
    The client must itself be version 1.11.0 or later to do this (an
    older one is told to update first), and a Steam Deck is only
    offered versions that include a Steam Deck server: 1.11.0 and
    later.
  - The internet relay works the same way: connect once on its own
    network from a client that has the relay code.
  Other commands:
    password          make a new strong password and print it
    password show     print the one in use
    password choose   type one of your own (12 or more characters)
    uninstall         remove the server
  Installing again keeps the password already set. If yours is one you
  chose yourself and it is short, replace it with "password".

RASPBERRY PI (RETROPIE)
  The server for a Raspberry Pi running RetroPie (deskbridge-pi, from
  1.14.0-alpha.20) was withdrawn in 1.14.0-alpha.28: releases from then
  on have none, and a Pi running Batocera has its own (see BATOCERA).
  One already installed keeps working as it is. The client still knows
  it for what it is, and on an update says that the new version has no
  Raspberry Pi server and leaves it alone. To remove it from a Pi:
    sudo /opt/deskbridge/deskbridge-pi uninstall


BATOCERA
  Deskbridge for Batocera lets a client on a Windows PC see and control
  a Raspberry Pi running Batocera: the game menu and the games, with
  the keyboard, the mouse and an Xbox controller held at the PC, and
  with sound. New in 1.14.0-alpha.27, made for Batocera 44 on a
  Raspberry Pi 4, and not yet tried on a real one: see "If something is
  wrong" below.

  To install, from the Windows PC, with nothing to type on the Pi:
    1. Download Deskbridge-VERSION-Batocera.zip from the release of the
       version wanted (the one your client says it is):
         https://github.com/davidkozera/Deskbridge/releases
    2. Open the zip (double-click it). Inside is one folder, "system".
    3. Open Batocera's network share: in File Explorer's address bar
       type \\BATOCERA\share and press Enter. (If that name is not
       found, use the Pi's address instead: \\192.168.x.x\share. It
       is under MAIN MENU > NETWORK SETTINGS in Batocera.) If Windows
       asks who you are: user root, password linux, unless you have set
       your own in Batocera's security settings.
    4. Drag the "system" folder from the zip onto the share's window,
       and answer yes to merging it with the "system" folder that is
       there. That puts two things in place:
         share\system\deskbridge\deskbridge-batocera   the server
         share\system\services\deskbridge              what starts it
    5. Restart Batocera (press Start on the controller, then QUIT >
       RESTART SYSTEM), so that it notices the new service.
    6. Switch the service on: Start > SYSTEM SETTINGS > SERVICES, and
       turn DESKBRIDGE on. It starts at once, and with Batocera from
       then on.
    7. Get the password it made for itself: on the PC open
         \\BATOCERA\share\system\deskbridge\config\password.txt
       (Notepad will do). It is one line, like 7ave-3nxq-btrv.
    8. In the Deskbridge client, connect to the Pi's address (or
       BATOCERA) with that password.

  Or from a terminal (SSH to the Pi as root, password linux unless you
  changed it), in one line, with the version wanted in place of VERSION:
    wget -O /tmp/dbb https://github.com/davidkozera/Deskbridge/releases/download/vVERSION/deskbridge-batocera && chmod +x /tmp/dbb && /tmp/dbb install
  which puts both files in place, switches the service on, starts it
  and shows the password.

  Everything is in /userdata/system/deskbridge (the program, "config"
  with the password and relay settings, log.txt), the one part of
  Batocera that an upgrade of Batocera leaves alone; so Deskbridge
  survives upgrades. It runs as root, as everything on Batocera does.

  A word on that password file. Batocera's share is open to anyone on
  your network who knows Batocera's own password, and that is "linux"
  on every Batocera until you change it (SYSTEM SETTINGS > SECURITY).
  Anyone who can open the share can read Deskbridge's password, and
  for that matter change anything on the Pi. Turning Batocera's
  security on closes both.

  The screen is read straight from the display, so the picture is
  whatever the Pi is showing, at the size Batocera runs at. Should that
  fail three times running, the server falls back to Batocera's own
  screenshot tool, which works but gives only a few pictures a second;
  the status line in the client says which is in use.

  Reading it quickly (1.14.0-alpha.28). The display's memory is slow
  to read on a Pi, so the server reads as little of it as it can:
  - It keeps each picture's memory in view between reads instead of
    setting that up every time, and copies with all four of the Pi's
    cores at once.
  - It reads in step with the display. It waits for each refresh of
    the screen and reads only if the display has turned to a new
    picture since the last read, so every picture drawn is read once,
    as soon as it is shown, and a still screen such as a menu is not
    read at all. (If the display will not say when it refreshes, it
    looks by the clock instead, and the log says so.)
  - A new picture is read whole, once the graphics hardware has
    finished drawing it (1.14.0-alpha.32: a program hands its picture
    to the display before the drawing is done, and reading it at once
    could catch it half drawn). Versions alpha.28 to alpha.31 read only
    the bands of a picture in which one row in eight had changed; that
    is wrong for anything that moves, since a figure crossing a band
    without touching the row looked at was left behind there, and it
    showed as the picture breaking up along horizontal lines in games.
  - While a game runs it reads at half size: every second pixel of
    every second row, 960 by 540 from a 1080p screen. A game is drawn
    small and blown up to fill the screen, so little is lost, and it
    is half the reading and a quarter of the encoding and sending.
    Batocera's menus stay at full size. The status line in the client
    says when it is at half size. A game is known by the game menu
    having started something that keeps running (1.14.0-alpha.30;
    before that it looked for Batocera's launcher by a name it no
    longer has, and never found a game).
  - A picture has to be read before the program drawing it comes back
    round to the same memory and starts the next one there; a read that
    is overtaken is part one picture and part the next, which shows as
    tearing: a line across the picture with the two halves out of step.
    From 1.14.0-alpha.30 the server checks after every read whether it
    was overtaken (from alpha.32, by whether the screen refreshed
    while the read went on), and throws such a read away. If reading at full size
    keeps being overtaken (a full-size read takes about a frame and a
    half on a Pi 4), it goes to half size until the screen is still
    again, whether or not it took what is running for a game; the
    status line then says "at half size while it is moving fast".
    With games set to full size (below) it cannot do that, and fast
    movement may tear: that is the cost of full size on a Pi 4.
    To have games at full size, from the client (1.14.0-alpha.29):
    right-click the Pi's tab while connected and tick "Show games at
    full size (slower)". It is kept with that saved connection and
    told to the Pi each time you connect; untick it to go back. The
    item is on the menu only for a connection to a Batocera server.
    Every connected client sees the one picture, so while any client
    that has asked for full size is connected, all of them get it.
    Or for everyone, always, on the Pi: make a file called fullres.txt
    beside the program (on the share: system\deskbridge\fullres.txt;
    an empty text file will do); delete it to go back.
    Either way it takes effect within a second or two, with no restart.
  "probe" says what a read costs each of these ways on your Pi.

  Controls. The keyboard and the mouse work as ones plugged into the
  Pi. An Xbox controller held at the PC works as an Xbox 360 controller
  plugged into the Pi (the client passes it on while the Pi's tab is in
  front). The first time, Batocera may ask to set the new controller
  up, or do it by itself, as for any controller; the keyboard works the
  game menu too.
  The pointer shows only in the few places Batocera has one.

  Sound is whatever Batocera is playing, recorded from its sound
  system with whichever of its recorders is there; the log says which.

  Video. Moving pictures are sent as H.264 video, encoded by the Pi's
  processor (two of its four cores at most), or as changed areas only
  if Batocera's ffmpeg cannot do that. A Pi 4 also has an H.264
  encoder of its own, which would spare the processor, but on Batocera
  44 it cannot be used: its device does not answer at all (opening it
  never returns, for ffmpeg, gstreamer or the kernel's own tool alike),
  so from 1.14.0-alpha.32 the server no longer tries it. "probe" says
  what the Pi's firmware and start-up settings are, which is where the
  cause is likely to be, and how fast the processor encodes at half
  and at full size. Playing through the
  remote picture costs the Pi some of the power the game wants: lighter
  systems (8 and 16 bit consoles, arcade) leave room for it, heavier
  ones may slow down.

  If something is wrong. From SSH run
    /userdata/system/deskbridge/deskbridge-batocera probe
  It says what Batocera is running, which tools it has, what the
  display hands over (saving a picture of it), whether input devices
  can be made, and tries each sound recorder and the video encoder. All
  of it also goes into probe.txt beside the program, readable over the
  share (share\system\deskbridge\probe.txt), with no password in it.
  That and log.txt in the same folder say what a real Batocera does
  that was not expected.
    deskbridge-batocera status          what is running, and the password
    deskbridge-batocera password        make a new password
    deskbridge-batocera password choose type one of your own
    deskbridge-batocera uninstall       stop it and take the service away

  Updating is done from the client like any other server (see
  UPDATING): the Pi takes its own update, signed in its own name, and
  restarts into it.


KINDLE
  Deskbridge for Kindle lets a client on a Windows PC see a jailbroken
  Kindle's screen and tap it: whatever the Kindle is showing, the
  Homelab dashboard included. New in 1.14.0-alpha.33, made for a Kindle
  Paperwhite (11th generation) on firmware 5.19.2, and not yet tried on
  a real one: see "If something is wrong" below. The Kindle must be
  jailbroken, with library items that are scripts working (as they do
  after the usual jailbreak and its hotfix).

  What it is and is not. An e-ink screen changes a few times a second
  at best, so this is for looking at the Kindle and working its
  screens, not for anything that moves. There is no keyboard and no
  sound: the left mouse button is a finger, and a drag is a swipe.

  To install, with the Kindle connected to the PC by its USB cable:
    1. Download Deskbridge-VERSION-Kindle.zip from the release of the
       version wanted (the one your client says it is):
         https://github.com/davidkozera/Deskbridge/releases
    2. Open the zip. Inside are two folders, "deskbridge" and
       "documents".
    3. Open the Kindle in File Explorer, and drag both folders onto
       its top level (where its own "documents" folder is), answering
       yes to merging "documents". That puts in place:
         deskbridge\deskbridge-kindle        the server
         deskbridge\setup.sh                 what the library items run
         documents\Deskbridge.sh             the library item Deskbridge
         documents\DeskbridgeProbe.sh        the item Deskbridge Probe
    4. Eject the Kindle and unplug it. If the Homelab dashboard is
       open, tap Exit to get to the library.
    5. In the library, tap Deskbridge. After a few seconds it writes
       on the screen that it is running, the Kindle's address, the
       password it made for itself, and whether it will start with the
       Kindle. (The same is put in deskbridge\status.txt, for reading
       over USB.) Tapping anything puts the library back.
    6. In the Deskbridge client, connect to that address with that
       password.

  Tapping Deskbridge again at any time shows the address and password
  again, and starts the server afresh.

  Starting with the Kindle. Tapping Deskbridge writes one small file
  into the Kindle's own system, /etc/upstart/deskbridge.conf, which
  starts the server about twenty seconds after the Kindle's screens
  are up. Three things keep it from ever getting in the Kindle's way:
  - It holds nothing up: the job is over at once, and the starting is
    done in the background.
  - A file named disable.txt in the deskbridge folder switches it off.
    Make one over USB (an empty text file will do) and the server is
    not started. Tapping Deskbridge in the library while it is there
    also stops the server and takes the start-up file away again;
    delete disable.txt and tap Deskbridge to have it back.
  - If the Kindle restarts three times within a minute of Deskbridge
    starting, Deskbridge stops starting itself, and says so in
    deskbridge\log.txt, until Deskbridge is tapped in the library.
  An update of the Kindle's firmware from Amazon replaces the Kindle's
  system, and with it that file (and usually the jailbreak). After
  one, tap Deskbridge once more.

  Where things are. Everything is in the "deskbridge" folder on the
  Kindle's drive: the program, "config" with the password
  (config\password.txt) and relay settings, log.txt and status.txt.
  The server never runs from there: it runs from a copy in the
  Kindle's memory, so the drive can be handed to a PC over USB, and
  the files replaced, while it runs. It runs as the Kindle's
  administrator, which reading the screen and touching it need.
  Anyone who can plug the Kindle into a computer can read the password
  file.

  Being reachable. A Kindle's own firewall turns away everything that
  comes to it from the network. While the server runs it keeps one
  rule there that lets clients reach its port (47600), and looks every
  minute that the rule is still in place. The rule is gone when the
  Kindle restarts and put back when the server starts.

  Staying awake. The Kindle is kept from going to sleep while a client
  is connected, or while it is on a charger. Otherwise it sleeps as it
  always does, and a sleeping Kindle turns its Wi-Fi off: it cannot be
  reached until someone wakes it with its button. So to reach it at any
  time, leave it on a charger. (The Homelab dashboard has its own
  rules: at night it puts the Kindle to sleep with the Wi-Fi off even
  on a charger, and the Kindle cannot be reached then either.)

  Taps. A tap is written into the Kindle's own touch screen device
  (whichever of /dev/input/event* reports where fingers are), in that
  device's own measure, as the sequence a finger makes: its place, a
  touch number, "touching", and the matching release. Whatever reads
  the touch screen takes it for the glass: the Kindle's own screens,
  and the Homelab dashboard too, which keeps the touch screen to itself
  (what is written into the device goes to whoever is keeping it).
  deskbridge\log.txt says which device is used, where the first five
  taps of each session were written, and any error opening or writing
  to it. (Up to 1.14.0-alpha.34 a tap was held back whenever a program
  kept the touch screen to itself, which is why none arrived.)

  Updating. Like every other server: Check for updates in the client
  sends a Kindle its own signed update, and the server restarts as the
  new version on its own. The version before is kept beside it, and
  put back if the Kindle restarts before the new one has run a minute.

  The relay works as on any server: put relay.txt in deskbridge\config
  (see INTERNET) and tap Deskbridge.

  If something is wrong, tap Deskbridge Probe in the library. It asks
  for one tap of the screen, then writes deskbridge\probe.txt and
  deskbridge\deskbridge-screen.png: what the Kindle says about its
  screen, its touch screen, its storage and its start-up jobs, what a
  real tap looks like, and the picture as Deskbridge reads it. Neither
  holds the password or the Kindle's address. deskbridge\log.txt is
  the server's own log, and deskbridge\setup.log what the last tap of
  a library item did.

  To remove it: make disable.txt in the deskbridge folder, tap
  Deskbridge in the library (which stops it and removes the start-up
  file), then delete the deskbridge folder and the two files in
  documents over USB.

QNAP NAS
  Deskbridge for a QNAP NAS shows HD Station (HybridDesk Station): the
  screen the NAS puts out of its HDMI port, with QNAP's own desktop of
  apps on it. A Deskbridge client on a Windows PC connects to the NAS
  like any other server and sees that screen, works it with the mouse
  and keyboard, and hears it. New in 1.14.0-alpha.25, built for NAS
  models with an Intel or AMD processor (such as the TVS-682) running
  QTS 5, and not yet tried on a real NAS: see "If something is wrong"
  below.

  What you need on the NAS:
    - HD Station, installed and started (App Center). Its screen is
      the only desktop a NAS has; Deskbridge adds nothing of its own.
    - Something on the HDMI port. HD Station may not start its screen,
      or may give it a small size, with nothing plugged in: a
      television, a monitor or an HDMI dummy plug all do. The size of
      the picture is whatever HD Station chose for what is plugged in.

  To install:
    1. Download Deskbridge-VERSION-QNAP.qpkg from the release of the
       version wanted (the one your client says it is):
         https://github.com/davidkozera/Deskbridge/releases
    2. In QTS open App Center. The package is not signed by QNAP, so
       first allow that: the gear at the top right > General > "Allow
       installation of applications without a valid digital signature".
    3. Click the "Install Manually" button (top right), choose the
       .qpkg file, and click Install. Deskbridge starts by itself, now
       and whenever the NAS starts.
    4. Get the password it made for itself. Sign in to the NAS over
       SSH as an administrator (Control Panel > Network & File Services
       > Telnet / SSH turns SSH on) and run:
         sudo /etc/init.d/Deskbridge.sh password show
    5. In the client, connect to the NAS's address with that password.
  If QuFirewall is on, allow TCP port 47600 from your network.

  It runs as the NAS's administrator, as apps on a NAS do, and keeps
  everything in its own folder: the program, the password and relay
  settings (in "config"), and log.txt. Removing it in App Center
  removes all of that.

  The screen is read from HD Station's display, and the mouse and
  keyboard are worked through it; nothing in HD Station or QTS is
  changed. HD Station is found by looking for its display among the
  running programs, so it does not matter which volume it is on.
  Containers that run a display of their own are passed over.

  Sound is whatever HD Station is playing, recorded with HD Station's
  own sound system. If HD Station is not playing through a sound
  system at the time (nothing has made a sound yet), there is none to
  record: the server looks again every quarter of a minute while a
  client is listening.

  Video. Things that are still cost almost nothing. Things that move
  (a film in a browser or Plex) are sent as video when the NAS has an
  ffmpeg that can encode it, and as changed areas when it has not,
  which is noticeably less smooth. The server uses the first that
  works of: a file called ffmpeg in its own folder, then the NAS's
  own. Which it found, and what that can encode, is in log.txt and in
  the answer to "probe" below. Two of the NAS's processor cores at
  most are given to encoding.

  For managing the NAS itself, add a browser (Chrome or Firefox) from
  HD Station's own list of apps, and open QTS in it at
  http://127.0.0.1:8080 (or whichever port your NAS uses): that gives
  you App Center, Container Station, File Station and firmware updates
  in the remote screen. Plex has an HD Station app of its own.

  From SSH, as an administrator:
    sudo /etc/init.d/Deskbridge.sh status          what is running, the
                                                   password, the screen
    sudo /etc/init.d/Deskbridge.sh password show   the password
    sudo /etc/init.d/Deskbridge.sh password        make a new password
    sudo /etc/init.d/Deskbridge.sh password choose type one of your own
    sudo /etc/init.d/Deskbridge.sh probe           see below
  Starting, stopping and removing are done in App Center.

  If something is wrong. Run "probe": it lists the displays found
  running on the NAS and how each was started, tries to get onto the
  likeliest, saves a picture of what it read (deskbridge-screen-1.png
  in the app's folder) and tries the sound recorder and the video
  encoder. Its answer and the end of log.txt say what a NAS does that
  was not expected. It shows no password.
    - "HD Station is installed but its screen is not running": plug
      something into the HDMI port, then stop and start HD Station in
      App Center.
    - A picture, but small (such as 1024x768): HD Station found no
      display to size itself for; use the dummy plug.
    - The wrong screen (a container's): stop that container, or send
      the "probe" answer so that the choice can be made better.

  Updating is done from the client like any other server (see
  UPDATING): the NAS takes its own update, signed in its own name, and
  restarts into it. App Center then shows the new version in its short
  form (1.14.0-alpha.25 is 1.14.0a25 there). Installing a newer .qpkg
  over it by hand works too, and keeps the password.


UPDATING
  New versions are published at
  https://github.com/davidkozera/Deskbridge/releases

  The client checks there when it starts and a few times a day. It
  also asks every saved connection that has a remembered password which
  version its server runs, whether or not you are connected to it. This
  check shows and controls nothing on those PCs and does not disturb
  anyone using them. When a newer version exists, or any of those
  servers runs an older version than this PC, an Update button appears
  in the left pane, saying how many PCs it covers, and the window title
  says an update is available. One click then:

    1. downloads the new setup program and checks its signature;
    2. sends it to the connected PC and to every other saved server
       that is behind and can be reached, all at the same time. Each
       checks the signature itself and installs it (connections to it
       drop for a few seconds while its service restarts);
    3. updates this PC. Windows asks for administrator approval once;
       the client then closes and reopens by itself.

  A saved server that is off, asleep or away is skipped and picked up
  by a later check. One without a remembered password is updated the
  next time you connect to it. Servers older than 1.5.0 cannot answer
  the version check, so they are taken to need the update, and they
  receive it over an ordinary connection, which takes the place of
  anyone else connected to them at that moment.

  Release channels (More > Releases)
    Mainline   finished versions. This is what every PC follows unless
               you choose otherwise.
    Beta       test versions that are nearly ready.
    Alpha      experimental versions, where new features are tried
               first. Expect faults.

    The choice belongs to this client. After changing it, the Update
    button offers to move this PC, the PCs it is connected to and the
    other saved servers to the newest version of that channel. Nothing
    changes until you click it.

    Each channel means its own builds: choosing Alpha gets the newest
    Alpha build, and choosing Beta the newest Beta build, of the
    version number being worked on. You can go from either to the other
    and back (the button then reads "Switch ... to"). A channel takes a
    more settled channel's version only when that has moved on: Alpha
    and Beta take the finished version once it is out, and Alpha takes
    a Beta version of a later number.

    To go back, choose Releases: Mainline and click the button, which
    then reads "Switch ... to" the newest Mainline version. A PC on
    Mainline is never moved back to a test version of the same or an
    earlier number, nor to any older Mainline version. If a remote PC
    can no longer be reached after a test version, run the Mainline
    setup program on it.

    Versions before 1.14.0-alpha.13 and 1.14.0-beta.7 could move from
    Alpha to Beta but not from Beta to Alpha of the same number, and
    Alpha was offered the Beta build when both existed. A PC still on
    one of those first has to take the newer build of the channel it
    is on; after that, changing channel works both ways.

    Every PC must run 1.10.0 or later before it can take a Beta or
    Alpha version, so update on Mainline first. If two clients set to
    different channels use the same server, each offers to move it to
    its own channel; choose the same channel on both.

  - Updates are only accepted if they carry the publisher's signature,
    so a tampered or unofficial setup program is refused on both PCs.
  - A server that was started by hand (not installed) cannot update
    itself; run setup on that PC instead.
  - "Check for updates", at the bottom of the left pane, looks straight
    away instead of waiting for the next check (the client looks by
    itself when it starts and every six hours). It looks up the newest
    version on the release channel you follow, asks every saved PC that
    has a remembered password which version it runs, and lists this PC
    and each of them in the pane: up to date, can be updated, or not
    answering. Whatever can be updated is then on the Update button.
  - What an update did is recorded in update.log in
    C:\Program Files\Deskbridge.

USING THE CLIENT
  The left pane holds every setting, in three sections (Connection,
  Picture, Remote PC); the remote screen is on the right. The narrow
  strip between them hides or shows the pane.

  The client follows Windows: light or dark, whichever Windows is set
  to for apps, with your accent colour on the Connect button and the
  switches. It changes over by itself when the Windows setting does.

  The pane starts hidden. On launch the client reopens the tabs that
  were open when it was last closed (each saved connection among them
  with a remembered password) and puts the same one in front. If none
  were open it connects to nothing and the pane opens. The pane also
  opens on its own when details are missing, a connection fails, or you
  close the last connection.

  YOUR PCS
  While no connection is open, the right-hand side shows a card for
  each saved connection: a small picture of its screen as it was last
  seen, its name, and how its PC is: "Online" with its version, "Not
  answering", "Password not accepted", or "Password not saved". Click a
  card to connect; one without a saved password asks for it first.

  - Only connections saved with "Remember password" can say whether
    their PC is online: the client asks them quietly, once a minute
    while the cards are on show, without disturbing anyone using them.
  - The pictures are kept in your Windows profile (in the folder
    AppData\Roaming\Deskbridge\previews), encrypted for your Windows
    account like the remembered passwords, and each is deleted when
    you Forget its connection.

  WATCHING VIDEO
  When something on the remote screen is moving (a film, a game), the
  server sends that as video. From 1.14.0 it also keeps it smooth and in
  step with the sound:

  - The server takes each picture as Windows presents it, in step with
    the video being played, and marks it with the moment it was taken.
  - The client holds each video frame for a moment and shows it a fixed
    time after it was taken: about a tenth of a second, the same as
    sound takes to come out of this PC's speakers. Frames then play as
    evenly as they were taken however unevenly the network delivered
    them, and lips match voices.
  - This applies only while video is playing. Ordinary work (typing,
    the pointer, windows) is shown the moment it arrives, as before.

  When a connection drops (1.14.0-alpha.12, with a server that has it
  too): the tab keeps showing the picture it had, with "Reconnecting..."
  across it, where it used to go black. When the connection is back the
  remote PC sends only what you missed and what has changed since, not
  the whole screen again, so on a slow link the picture is right at once
  instead of filling in over several seconds. The remote PC keeps its
  side of this for a minute and a half after a connection drops (and not
  at all when you disconnect or close the tab yourself); after that, or
  if it restarted, it sends everything as before.

  Sound (1.14.0-alpha.12) crosses as AAC, the compression music and
  film sound use, at 160 kbit/s. It used to cross exactly as recorded,
  at 1,500 kbit/s, which over the internet could be more than the
  picture needed. Windows does the encoding and decoding itself; a
  Steam Deck encodes with ffmpeg. If either end cannot, or it fails,
  sound is sent as recorded, as before, and "Save diagnostics" says so.
  To have it sent as recorded always, close the client, open
  %APPDATA%\Deskbridge\client.txt in Notepad and set "rawsound=1".

  Keeping pace, without being asked (1.14.0-alpha.12):
  - If this PC cannot decode and draw video frames as fast as they
    come, it tells the remote PC how many a second it can manage and is
    sent no more than that. Fewer frames on time look better than more
    frames late. The limit lifts by itself.
  - A Windows remote PC running on its battery sends no more than 30
    frames a second (15 with Windows' battery saver on), and says so in
    the pane. A file called nobatterysaving.txt beside the server on
    that PC switches this off.
  - With the client's window minimised, the tab in front lets its
    picture sleep after twenty seconds, as tabs behind it do. Its sound
    carries on. Restoring the window wakes it.
  - A Steam Deck's encoders step back for whatever else wants the
    processor, so the game being played comes first.

  Quicker to answer, and lighter (1.14.0-alpha.14):
  - What you do is shown sooner. The remote PC used to look at its
    screen at fixed moments (every 33 ms at 30 frames a second), so a
    key you pressed just after one look waited for the next. Now a key,
    a click or a turn of the wheel makes it look again a few
    milliseconds later, and for a quarter of a second afterwards it
    looks four times as often. A screen nobody is touching is looked at
    no more often than before.
  - Over the internet, a new connection (or a tab waking, or a change
    of screen size) first shows the whole screen small and soft, in one
    piece of 40 KB or so, and then fills in sharp. You can see where
    you are at once and start to work, where before the picture arrived
    strip by strip. On the home network, where the sharp picture is
    there in a blink anyway, this is not done.
  - Text and windows are packed with zstd in place of deflate: on a
    screen of text, about a third smaller, packed twice as fast and
    unpacked half as fast again. Nothing is lost either way; it needs
    both ends on this version, and is the older way otherwise.
  - Photographs and the like are JPEG, as before, but on Windows the
    work is given to Windows' own JPEG codec when that is the quicker.
    This is tried, not assumed: each time the client or the server
    starts, a separate copy of it tries Windows' codec against the
    built-in one, on test pictures, both ways. Only if the pictures
    come out right, and quicker, is it used; and if it ever fails later
    the built-in one does that piece and, after a few failures, takes
    over for good. "Save diagnostics" says what was found. A file
    called nowic.txt beside the client or the server keeps it off.
  - The client's window is redrawn only where the picture changed. A
    blinking cursor on a 4K screen used to mean drawing all 8 million
    pixels to the window; now it is the few thousand around the cursor.
  - Both ends use the same memory over and over for messages and for
    the working copies of each piece of screen, where they used to
    take new memory for each and leave it to be tidied away. For a
    strip of screen that is a few kilobytes of new memory in place of
    half a megabyte, so there is less tidying, and fewer of the short
    pauses tidying causes.

  Scrolling that does not wait, and what you are looking at first
  (1.14.0-alpha.15):
  - Scrolling. Over the internet, turning the wheel used to do nothing
    until the turn had reached the remote PC and the new picture had
    come back. Now the client watches what happens when you scroll:
    which part of the screen moves, and how far for each click of the
    wheel. Once it has seen the same thing twice it stops waiting. You
    turn the wheel and that part of the picture moves at once, with a
    plain band in the page's own colour where the lines that have
    scrolled into view are still on their way; they fill in a moment
    later. It is a guess, so it is taken back when it is wrong: at the
    end of a page (the picture slips back, and nothing more is guessed
    until the page is seen to scroll again), or when something other
    than scrolling happens. The picture itself is never altered by a
    guess, only how it is shown.
    It is done only where it helps: when the round trip to the remote
    PC is 30 ms or more (so not on the home network), with the wheel
    alone (not with Ctrl, Shift or Alt), and not with the experimental
    "graphics card draws the video" switch on. It has to learn each
    window afresh, so the first two turns of the wheel in a window
    behave as before. "Save diagnostics" says how many turns were
    shown ahead and how many guesses were taken back.
    To switch it off, close the client, open
    %APPDATA%\Deskbridge\client.txt in Notepad and set
    "scrollahead=0". "scrollahead=2" does it on any connection, however
    quick, which is the way to see it at home.
  - What you are looking at goes first. On a slow connection a large
    change (a window opening, a page loading) crosses in pieces, and
    the pieces used to go from the top of the screen down. So a letter
    typed near the bottom while a page was still arriving waited for
    everything above it. Now the remote PC sends first whatever is
    nearest to where you are looking: the pointer, and the place where
    you are typing (Windows knows where the caret is in some programs;
    in the rest, the small change that follows each key press shows
    it). What lies within a couple of lines of those places is also
    sent at the picture quality you chose, where the rest of a slow
    link's picture is sent a little softer. The rest of the screen
    follows in order of distance. On a quick connection everything
    crosses at once and nothing changes. Windows and Steam Deck servers
    both do this; it needs nothing from the client.

  Tabs you are not looking at. A connection behind another tab used to
  be kept ticking over at a couple of frames a second, with its whole
  picture held in memory (33 MB for a 4K screen). Now, twenty seconds
  after you leave a tab, its remote PC is told to stop sending
  altogether: it lets go of its screen capture and video encoder, and
  this PC squeezes the tab's picture down to a megabyte or two and lets
  its video decoder go. The connection stays up, and copy and paste
  still works. Click the tab and the picture is back at once, as it was,
  followed within a moment by a fresh one from the remote PC. More >
  "Let tabs I am not looking at sleep" switches this off. It needs a
  server of 1.14.0-alpha.11 or newer; an older one is kept ticking over
  as before.

  Two experimental switches, at the bottom of the More menu, move more
  of the work of video onto the graphics cards. Both are off unless you
  switch them on, and both go back to the usual way by themselves if
  something fails:

  - "Draw video with this PC's graphics card": video that this PC's
    graphics card decodes is also converted, scaled and put on the
    screen by it, instead of being copied out and painted by the
    processor. It lowers the client's processor use most in a large
    window. While video plays, the whole picture is shown from the
    video (text that is not moving looks slightly softer until the
    motion stops). The pane says "decoded and drawn on the graphics
    card" when it is in use.
  - "Keep video on the remote PC's graphics card": a Windows server
    (1.14.0 or newer) converts each captured picture to video's colour
    layout on its graphics card and hands that straight to the card's
    encoder, instead of doing the conversion on its processor. It
    applies when one client is watching one monitor with fast screen
    capture on. The pane's note on how video is encoded ends "fed from
    graphics memory" when it is in use.

  These are new and depend on the graphics card and its driver. If the
  picture goes black, freezes, or shows the wrong colours while video
  plays, switch the one you turned on off again.

  If voices come a little before or after lips on your PC, there is an
  adjustment: close the client, open its settings file
  (%APPDATA%\Deskbridge\client.txt) in Notepad, and change the line
  "lipsync=0". The number is milliseconds added to the picture's wait:
  try 60 if the sound is late, -40 if the picture is. It can be from
  -200 to 300.

  WAKING A SLEEPING PC
  The client can wake a PC that has gone to sleep, using "Wake-on-LAN":
  a special packet that a sleeping PC's network adapter still listens
  for. Connect to the PC once while it is awake (client and server both
  1.14.0 or newer); it tells the client what it needs, and that is kept
  with the saved connection. From then on:

  - Connecting to it (the Connect button, or its card under "Your PCs")
    sends a wake-up first, in case it is asleep. The tab keeps trying,
    and connects once the PC is up, usually within a minute.
  - "Wake up", in the menu that opens with a right-click on its card or
    on its tab while not connected, sends one without connecting.
  - A tab that reconnects by itself never sends one, so a PC you let
    sleep is not woken again the moment it dozes off.

  The wake-up goes out two ways at once: from this PC, which works when
  both are on the same network; and through every other PC connected at
  the time, each of which broadcasts it on its own network. That second
  way is how to wake a PC from away: connect to a PC at home that is
  awake (through the relay, say), then connect to the sleeping one. A
  Steam Deck running the Deskbridge server can do the passing on too.

  And a third way, with no tab to open first (1.14.0-alpha.26): the
  client asks your other saved PCs to send the wake-up, connected or
  not. Each one it can reach, by its own address or through the relay,
  broadcasts it on its own network and says that it did. So one PC
  that is always on at home (a NAS running the Deskbridge server is
  ideal) wakes the rest from anywhere. Nothing shows on those PCs and
  nobody using them is disturbed. It needs their saved passwords, and
  servers at 1.14.0-alpha.26 or newer: an older one is asked and does
  nothing.
  - "Wake up" asks them straight away, and its message then names the
    ones that sent it (or says that none could).
  - Connecting asks them only if the PC has not answered within three
    seconds, since one that is awake needs none of it.

  What it depends on, which Deskbridge cannot change:
  - The packet cannot cross the internet by itself. Something awake on
    the sleeping PC's own network has to send it: this PC, or another
    Deskbridge server there.
  - The sleeping PC's network adapter must be able to listen while
    asleep. Wired adapters nearly always can. Wi-Fi adapters often
    cannot, or only on some PCs; and many laptops, most Windows on Arm
    ones among them, sleep in a way ("Modern Standby") that turns the
    adapter off. If a PC will not wake over Wi-Fi, a network cable is
    the fix that works.
  - Waking may also need turning on in the PC's firmware (BIOS) setup,
    under a name such as "Wake on LAN" or "Power on by PCI-E".
  - It wakes a PC from sleep and usually from hibernation. From fully
    shut down, only on some PCs.
  - A Steam Deck cannot be woken this way.

  On the server's side, Windows has a setting for each network adapter,
  "wake on magic packet", which is often off for Wi-Fi. The Deskbridge
  server turns it on for adapters that have it off (once for each: the
  adapter drops off the network for a moment as it changes), and leaves
  alone those that have it on or cannot do it; what it did is in
  deskbridge.log. To stop it doing so, put an empty file called nowake.txt
  in the server's folder (C:\Program Files\Deskbridge).

  SEVERAL CONNECTIONS AT ONCE
  The Home tab (1.14.0-alpha.23). The strip of tabs is always there,
  and its first tab, Home, is the "Your PCs" screen with a card for
  each saved PC. Click it at any time to get back to the cards without
  closing anything: the connections stay open behind it, at their
  background rate, and click a card to open another or to go to the
  one already open. Home cannot be closed or dragged elsewhere. From
  full screen, clicking Home on the toolbar leaves full screen first.

  Each connection has a tab in the strip above the remote screen,
  labelled with its connection name and a dot: green when connected,
  amber while connecting, grey when not connected, and your accent
  colour while another PC is in control. To open another, pick or type it in
  the pane and click Connect: it gets a tab of its own and the ones
  already open stay connected (up to 12).

  - Click a tab to switch to it. Ctrl+Alt+PageDown and Ctrl+Alt+PageUp
    step to the next and previous tab, which also works in full screen.
  - The strip ends with four icons; rest the pointer on one to see
    its name. The signal bars show how good the connection in front is,
    one to four of them, and open a card with the details: how the
    connection reaches the PC, its speed and round trip as the server
    measures them, the frames arriving each second, and the remote
    screen's size. (Few frames arrive while nothing on the remote
    screen is changing; that is normal.) Click the bars again, or the
    remote screen, to close it. The loudspeaker beside them turns the
    remote PC's sound off and on for the connection in front: it is
    the "Play sound from the remote PC" setting, so off means the
    server sends no sound at all, and it is remembered with the
    connection. "Send to remote PC" opens a menu
    (Ctrl+Alt+Del, Lock, Task Manager and so on) and "Full screen" does
    what it says.
  - In full screen the strip is put away. Rest the pointer at the very
    top edge of the screen, in the middle, and it slides down as a
    toolbar: the tabs, the same icons, and "Exit full screen". It
    slides away once the pointer has left it. It is only as wide as it
    needs to be, so the remote PC's own top corners stay within reach,
    and it does not appear for a pointer that is only passing the edge.
    Drag it by the dots at its left-hand end to move it along the top
    edge, out of the way of what is under it; click the pin at its
    right-hand end to keep it on show. Both are remembered.
  - Drag a tab along the strip to put the tabs in the order you like.
    The order is kept, and is the order they reopen in next time.
  - Right-click a tab to give its connection a colour and an icon, so
    it is easy to pick out: the colour tints the tab and the icon sits
    before the name. Both are kept with the saved connection, and show
    on its card under "Your PCs" too (right-click a card to choose them
    there). Choose "None" to take one off.
  - Click a tab's x, or middle-click the tab, to close that connection.
    The pane's Disconnect button closes the tab in front.
  - The tab in front is the one you see and control. It alone gets the
    keyboard and mouse, plays sound and shares copy and paste. The
    pane's Remote display and Remote resolution lists, "Send to remote
    PC" and Full screen are about it, and switching tabs puts its
    details in the pane's boxes.
  - The tabs behind stay connected at two frames a second, without
    sound or video for motion, so they cost little and their pictures
    are current when you switch to them.
  - Frames per second, picture quality and the switches belong to each
    connection: the pane shows those of the tab in front, changing one
    changes it for that connection only, and each saved connection
    remembers its own. A connection saved before version 1.7.0 starts
    with whatever the pane shows when you connect.
  - A tab whose label ends in "(connecting...)" is still connecting or
    is reconnecting; "(not connected)" means the attempt failed or
    another PC took that connection over. Click Connect to try again,
    or close the tab.
  - A remote PC can be open in one tab only.

  If a connection is lost (a network blip, the remote PC restarting,
  this PC waking from sleep), its tab reconnects by itself: it tries
  after 1, 2 and 4 seconds and then every 8, for as long as it takes,
  and returns to full screen if that is where you were. The same goes
  for the saved computer at launch if it is not answering yet. To give
  up, close the tab (or click "Stop trying" in the pane). A tab does not
  reconnect if the password is refused, or if the server dropped it to
  make room for another PC (a ninth one, or any second one on a server
  older than 1.8.0).

  SEVERAL PCS CONNECTED TO THE SAME REMOTE PC
  From version 1.8.0 a server serves up to 8 PCs at once (before, a new
  connection took the place of the old one). They all see its one real
  screen; it does not give each its own desktop.

  - One PC at a time has the mouse and keyboard. A PC takes control by
    clicking, typing or scrolling on the remote screen, by dropping
    files on it, or with one of the "Send to remote PC" actions. Moving
    the pointer over the remote screen does not take control.
  - While another PC is in control you are watching: its pointer is
    drawn on the picture, the tab says "(watching)", and a "Take
    control" button sits at the top of the remote screen (in full
    screen too). Whatever the other PC was holding down is let go when
    control passes.
  - Each connected tab shows, in a small badge after the name, how many
    PCs are connected to that remote PC (1 when it is only you). Point
    at the number and it names them, each by its own computer name,
    marking this PC and, when there are several, the one in control.
    New in 1.14.0-alpha.21. It needs both ends at that version or
    newer: a server older than that sends no count, so its tab has no
    badge, and a client older than that is listed by its address
    instead of its name. A tab too narrow to fit the badge leaves it
    out. (A Steam Deck, NAS or Batocera lets every connected PC use the
    mouse and keyboard, so nobody there is marked as in control.)
  - Each PC chooses which of the remote PC's displays it shows, and has
    its own frame rate, quality and sound. Every PC with sound ticked
    hears it.
  - The resolution is the remote PC's own, so it changes for everyone.
    Only the PC in control can change it, and a connection's saved
    resolution is applied when it connects only if no other PC is in
    control then.
  - Copy and paste is shared with the PC in control. Something you copy
    on your PC while watching is sent when you take control.
  - When the PC in control disconnects and one other is left, that one
    takes over; with several left, the first to act does.
  - A client older than 1.8.0 can connect alongside others and takes
    control the same way, but has no Take control button and does not
    see the other PC's pointer.

  A lost connection is noticed within about eight seconds even when
  nothing is happening on screen, because the two PCs check on each
  other every couple of seconds.

  Connection name              What you call this connection, such as
                               "Office laptop". It is also the list of
                               saved connections, most recent first:
                               picking one fills in everything else.
                               Leave it empty and the connection is
                               called by its computer. "New
                               connection..." at the end of the list
                               empties the boxes for one that is not
                               saved yet (it can be for a PC that is
                               already in the list, with another
                               display or resolution).
  Computer / Port / Password   Where to connect: the remote PC's name
                               or IP address. Switch on "Remember password"
                               to keep this connection's password
                               (encrypted for your Windows account).
  Save                         Keeps what is in the boxes without
                               connecting. To rename a connection, pick
                               it, type the new name and click Save;
                               this works while connected too. A new
                               address for a connection is saved the
                               same way. Connecting saves as well.
  Forget                       Removes the connection named, and its
                               saved password, from the list. It asks
                               first (1.14.0-alpha.19); "No" is what
                               Enter chooses.
  More                         Export connections: writes every saved
                               connection (name, computer, port,
                               password, resolution and display) to a
                               CSV file, as a backup or to carry to
                               another PC. The file holds the
                               remembered passwords as plain text, so
                               keep it somewhere only you can reach.
                               Import connections: adds the connections
                               in such a file to the list; one with the
                               name of a saved connection replaces it.
                               The file opens in Excel and can be
                               edited there; its columns are Name,
                               Computer, Port, Password, Resolution
                               (such as 1920x1080), Display (a number,
                               or "all"), then the connection's own
                               settings: Frames per second, Quality,
                               and yes or no for Sound, Allow sleep,
                               Copy and paste, Video for motion and
                               Fast capture; and last the tab's Colour
                               and Icon, by name (such as Blue and
                               Laptop; empty for none).
  Remote display               Which of the remote PC's displays to
                               show, or all of them side by side. Each
                               connection remembers its own. The list follows
                               displays being plugged in or removed.
                               While the lock screen or an admin prompt
                               is up, all displays are shown, because
                               those can appear on any of them.
  Remote resolution            Sets the display being shown to another
                               resolution, for example one that suits
                               the screen you are sitting at. Choose it
                               before connecting or while connected;
                               each connection remembers its own and
                               applies it when it connects. Only
                               resolutions that display offers can be
                               used (the list shows them once you have
                               connected). The change is temporary: the
                               remote PC puts its display back a minute
                               after you disconnect, or at once if you
                               choose "Leave as it is". Not available
                               while all displays are shown together.
  Frames per second            Up to 120. This is a ceiling, not a
                               promise: the rate actually arriving is
                               on the connection card (the signal
                               bars in the strip of tabs). Lower it
                               on a slow network. Above 60 needs the
                               remote PC's display set to a refresh rate
                               that high, and a screen on this PC that
                               can show it.
  Picture quality              Affects photos and video; text is always
                               sent pixel-perfect.
  Play sound from the remote PC
                               Also the loudspeaker icon at the end of
                               the tab strip.
  Let the remote PC go to sleep
                               Off: the remote PC stays awake so you can
                               always reach it. On: it sleeps on its
                               normal schedule, and you cannot wake it
                               from here. Stays as set until that PC
                               restarts.
  Share copy and paste         See COPY AND PASTE below.
  Use H.265 video for motion   See VIDEO FOR MOTION below.
  Fast screen capture          The Arm PC takes frames straight from its
                               graphics card, and only when the screen
                               changes: smoother, and far less work when
                               idle. The pane shows "Screen capture:
                               fast" when it is in use. If the picture
                               misbehaves, switch it off to go back to the
                               standard method; Deskbridge also falls
                               back by itself if fast capture fails.
                               From 1.14.0 it also asks Windows which
                               parts of the screen changed and fetches
                               only those, so a small change on a large
                               (1440p, 4K) screen costs the server very
                               little; the whole screen is fetched
                               afresh every few seconds as a check.
  Full screen                  (An icon at the end of the strip of
                               tabs.) Also Ctrl+Alt+Enter, which is the way
                               back out.
  Send to remote PC            (The other icon there.) A menu of things that cannot be typed
                               across: Ctrl+Alt+Del (also Ctrl+Alt+End
                               on the keyboard), Lock, Task Manager,
                               Sign out, Restart and Shut down. The
                               last three ask first. After Restart the
                               remote PC comes back by itself; after
                               Shut down someone has to turn it on.

  The options below Connect apply immediately, while connected.

  Click the remote screen to type on the remote PC: every key, including
  the Windows key and Alt+Tab, then goes there. Click in the pane or on
  another window to get your own keyboard back.

  Keys also stay on this PC while the pointer is on the title bar or the
  window is being dragged, so Shift-drag in PowerToys FancyZones and
  Win+arrow snapping work on the client window itself.

  To connect straight away from a shortcut:
      deskbridge-client.exe ARM-PC-NAME PASSWORD

  Signing in remotely: click or press a key to raise the lock screen,
  then type your Windows Hello PIN. Face and fingerprint sign-in need
  you to be at the PC.

VIDEO FOR MOTION
  A still screen is sent as exact pixels, so text stays perfectly sharp.
  When a large part of the screen keeps changing for more than about
  half a second (a film, scrolling, dragging a window), the server
  switches those areas to H.265 video, using the Arm PC's hardware
  encoder. About a third of a second after the motion stops it switches
  back and redraws those areas crisply. The rest of the screen stays
  pixel-perfect throughout. Short bursts, such as a window opening or
  closing, are always sent the standard way.

  - The client needs an H.265 decoder: install "HEVC Video Extensions"
    from the Microsoft Store if it is missing. Without it, H.264 (built
    into Windows) is used instead, and the client's pane says so.
  - Decoding is done by the client PC's graphics card when it can
    decode the codec, and in software otherwise (or if the card's
    decoder fails; Deskbridge then switches over by itself).
  - The pane shows which encoder and decoder are in use the first time
    video starts. You want "hardware" for the encoder and "on the
    graphics card" for the decoder. If the encoder says otherwise and
    the Arm PC runs hot, switch the option off.
  - "Picture quality" sets the video bit rate; "Frames per second" its
    frame rate.
  - If anything goes wrong with the encoder or decoder, Deskbridge falls
    back to the standard method by itself. Switch off "Use H.265 video for
    motion" to switch it off altogether.
  - Details of what the server tried are in deskbridge.log.

  Only the part of the screen that is moving becomes video (from
  1.14.0-alpha.11, between a client and server that both have it). A
  film playing in a window is encoded at the window's size, which is
  far less work than encoding the whole screen, and everything around
  it carries on being sent as exact pixels, at once. If the motion
  spreads (you scroll the page the film is on) the video widens to
  cover it within a third of a second; a few seconds after it shrinks
  again, so does the video. When most of the screen is moving, all of
  it is video, as before. The two experimental graphics-card switches
  use video of the whole screen.

  Three other things keep ordinary screen updates small:

  - Scrolling. When a page scrolls, the client is told to shift the
    picture it already has, and is sent only the strip that came into
    view. The same goes for anything Windows itself reports as moved.
  - Seen before. The client keeps the pieces of screen it is sent (as
    they arrived, compressed: up to 24 MB for a connection). When the
    same pixels are wanted again (a menu opening a second time, the
    button under the pointer lighting up, the window you switched back
    to) the server sends a few bytes saying which piece, and no
    picture.
  - Sleeping tabs. See "Tabs you are not looking at" under USING THE
    CLIENT.

COPY AND PASTE
  While connected, whatever you copy on one PC can be pasted on the
  other: text, formatted text, pictures and screenshots, spreadsheet
  cells, and files or folders copied in File Explorer.

  Files work the way they do in Remote Desktop: copying sends nothing.
  When you paste in File Explorer, Windows shows its usual copy progress
  window (with Cancel) and the files come across then. There is no size
  limit; one copy can hold up to 20000 items.

  - Paste files while still connected, and before copying something
    else on the PC they came from; otherwise the paste fails.
  - Files can be pasted into File Explorer and other places that accept
    dragged-in attachments, but not into programs that only understand
    ordinary file paths (a command prompt, some upload boxes).
  - Text, pictures and other content are sent as soon as they are
    copied, up to about 320 MB, so pasting them is instant.
  - Not carried across: content that only makes sense on the PC it was
    copied on, such as live links to another program's document.
  - On the Arm PC, copy and paste works while someone is signed in (not
    from the sign-in screen).
  - Switch off "Share copy and paste" in the client to stop it.

  DRAGGING FILES ONTO THE REMOTE SCREEN
  Drag files or folders from File Explorer on this PC and drop them on
  the remote screen. The remote pointer follows as you drag. When you
  let go, the files are offered to the remote PC the same way copied
  files are; once it has them, the client clicks the spot where you
  dropped them and presses Ctrl+V there, and Windows on the remote PC
  shows its copy progress window.

  A card in the bottom right-hand corner of the client shows them on
  their way: the file being sent, how much has gone, and how fast. Its x
  stops them (the remote PC then says the copy failed). The same card
  appears when files copied on this PC are pasted on the remote one.
  Files coming the other way are copied by File Explorer on this PC,
  which shows its own progress.

  - Drop on a folder window or the desktop and the files land there.
    Dropping on a folder's icon puts them in the folder that is open,
    not inside the icon's folder.
  - The click is a real click on the remote PC, so drop on the window
    you mean rather than on a button or a link.
  - It needs "Share copy and paste" switched on, and it replaces what is on
    the remote PC's clipboard.
  - With a server older than 1.7.0 the files reach the remote PC's
    clipboard but are not pasted for you: click where you want them and
    press Ctrl+V.
  - With several connections open, copy and paste is shared with the
    tab in front. When you switch tabs, what is on this PC's clipboard
    goes to the PC you switched to, so text or a picture copied on one
    remote PC can be pasted on another. Files copied on a remote PC can
    be pasted on this PC while that tab is in front, but not straight
    onto another remote PC: paste them here first, then copy them from
    here.

LIMITS
  - Ctrl+Alt+Del needs the installed service on the remote PC; a server
    started by hand cannot send it.
  - The PC must be awake. The service stops it idling to sleep, but
    closing the lid or pressing the power button still puts it to sleep
    unless you change that in Windows power settings.
  - "All displays" shows the displays as Windows arranges them, with
    black where none reaches. It is a large picture: expect it to be
    slower than a single display, and H.264 video may not be available
    for it.
  - Sound keeps playing on the Arm PC's own speakers too.
  - Every connected PC shares the one real screen; there are no
    separate desktops.

TROUBLESHOOTING
  The service writes deskbridge.log in C:\Program Files\Deskbridge.

  If the picture goes wrong (black or stale patches, the wrong colours):
  More > "Redraw the picture" has the remote PC send all of it again
  from nothing. Then click "Save diagnostics" at the bottom of the pane
  and send the file to the author, saying what you saw.

  "Save diagnostics" saves a text file of how things have been going
  for the last couple of minutes: a line a second of vital signs
  (frames, sizes, timings, memory, the connection's speed) and a line
  for each thing of note (video starting and stopping, a part being
  restarted), from this PC and from every remote PC connected at that
  moment (Windows or Steam Deck, 1.14.0-alpha.11 or newer). Click it
  soon after the trouble: older lines make way for newer. The file has
  no passwords, keys, relay codes or network addresses in it; it does
  have the names you gave your connections. Nothing is sent anywhere
  unless you send it. The record is kept in memory only.

  Three things are put right without your doing anything, and noted in
  that record with the word "repair": a video encoder or decoder that
  takes pictures and produces nothing is restarted (and passed over if
  it does it again); a client that stops acknowledging what it is sent,
  though it is plainly still connected, is no longer waited for; and a
  connection whose screen loop on the server has stopped turning for
  half a minute is closed, so that the client reconnects to a fresh
  one. Should that happen twice in two minutes on a Windows server, its
  worker is started afresh (the service brings it straight back, and
  the client reconnects by itself).

RUNNING THE SERVER WITHOUT INSTALLING
  deskbridge-server.exe can also be started by hand from a command
  prompt. It then shares the desktop until its window is closed, but
  cannot show the lock screen or admin approval prompts. Options (the
  client's settings override fps, quality, audio and sleep):
  -port 47600      TCP port
  -password X      use this password instead of the saved one
  -fps 30          maximum frames per second
  -quality 85      JPEG quality for photo and video areas
  -noaudio         do not send sound
  -allowsleep      do not keep the PC awake

SECURITY
  The connection is encrypted (TLS 1.3) and both ends prove they know
  the password. The installed service runs with full system rights, so
  anyone on your network with the password can control the PC,
  including approving admin prompts. Treat the password accordingly and
  do not forward the port to the internet. Only administrators can read
  the installed password file, and the file holding the relay's address
  and key.

  Guessing the password is limited, on Windows servers and Steam Decks
  alike:
  - Each wrong password from an address makes that address's next
    attempt wait a second longer before it is looked at, up to eight.
  - The fifth wrong password within 15 minutes shuts that address out
    for a minute, and each time it returns and fails again, for twice
    as long, up to an hour. Meanwhile its connections are closed at
    once, even with the right password, so the client reports that it
    could not connect: wait and try again.
  - A burst of wrong passwords from many addresses slows every address
    that has not given the right password in the last day. It never
    shuts anyone out, so nobody can lock you out of your own PC by
    failing on purpose, and your own PCs are not slowed.
  - Only a few attempts are looked at at once.
  Wrong passwords and shut-outs are written to the server's log with
  the address they came from (for a connection through the relay, the
  address the relay saw). The counts are forgotten when the server
  restarts.

REBUILDING AND PUBLISHING
  The source is Go, standard library only. Install Go 1.24 or later and
  run build.sh from the source folder (on Windows, in Git Bash). It
  builds the server and client for both processor types, stamps them
  with the icon and the version in the VERSION file, and packs them
  into dist/Deskbridge-Setup-<version>.exe.

  Publishing is automatic: when the VERSION file changes on the main
  branch, GitHub builds the setup program, signs it and publishes it as
  a release (.github/workflows/release.yml). Signing uses the private
  key stored as the repository secret UPDATE_SIGNING_KEY; its public
  half is in internal/update/key.go. A setup program built by hand is
  not signed, so it installs normally but is not offered as an update.
