# Deskbridge

A remote desktop tool for Windows PCs, including Windows on Arm: screen, keyboard, mouse, sound, copy and paste, and files, with a server that runs at startup and works at the lock screen.

Everything about installing and using it is in [README.txt](README.txt). Setup programs are on the [Releases](https://github.com/davidkozera/Deskbridge/releases) page.

## Internet relay

Deskbridge can reach a PC on another network through a relay, with no ports opened on any router. The relay is one small container, and this button creates it on Azure Container Apps in your own subscription:

[![Deploy to Azure](https://aka.ms/deploytoazurebutton)](https://portal.azure.com/#create/Microsoft.Template/uri/https%3A%2F%2Fraw.githubusercontent.com%2Fdavidkozera%2FDeskbridge%2Fmain%2Fazuredeploy.json)

1. Click the button and sign in to Azure.
2. Choose a subscription, create a resource group (for example `deskbridge`) and pick a region. Leave the other fields alone.
3. Click **Review + create**, then **Create**, and wait a minute or two.
4. On the finished deployment, open **Outputs** and copy **relayCode**. It looks like `https://name.region.azurecontainerapps.io#key`.
5. In the Deskbridge client, choose **More > Internet access: use the relay code I copied**, then connect once to each saved PC while on its own network.

The relay code holds the relay's key, so treat it like a password. It can be read again later under the deployment's Outputs, or pieced together from the container app's address and its `relay-key` secret.

### Optional: the relay's UDP hop

For PCs whose routers will not let them connect directly, the relay can have a UDP hop: a second small container, on Azure Container Instances, that passes UDP packets between the two. Sessions that would otherwise go through the relay as web traffic then behave like direct ones. It is optional; without it everything else works.

[![Deploy to Azure](https://aka.ms/deploytoazurebutton)](https://portal.azure.com/#create/Microsoft.Template/uri/https%3A%2F%2Fraw.githubusercontent.com%2Fdavidkozera%2FDeskbridge%2Falpha%2Fazuredeploy-udp.json)

1. Click the button, choose the same resource group and region as the relay, and enter the relay's key (the part of your relay code after the `#`).
2. On the finished deployment, open **Outputs**. **nextStep** is the command that tells the relay where the hop is; run it in Azure Cloud Shell with the relay's resource group filled in.
3. The relay itself must be version 1.14.0-alpha.18 or newer.

The hop serves only those who hold the relay's key, and is a second always-on container on your bill. See "The UDP hop" under INTERNET in [README.txt](README.txt). The template is [azuredeploy-udp.json](azuredeploy-udp.json).

What the relay does, what it costs to run and what it cannot see are described under INTERNET in [README.txt](README.txt). The template is [azuredeploy.json](azuredeploy.json).
